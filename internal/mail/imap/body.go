package imap

import (
	"context"
	"encoding/base64"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"mail/internal/domain"
	"mail/internal/mail/bodyfmt"
	"mail/internal/mail/idlewatch"
)

type imapLeaf struct {
	path        []int
	section     string
	part        *imap.BodyStructureSinglePart
	mediaType   string
	disposition string
	filename    string
	isolated    bool
}

func sectionString(path []int) string {
	parts := make([]string, len(path))
	for i, n := range path {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ".")
}

func parseSectionString(raw string) ([]int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	parts := strings.Split(raw, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

func decodeIMAPTransfer(data []byte, encoding string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		clean := strings.Map(func(r rune) rune {
			if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
				return -1
			}
			return r
		}, string(data))
		if out, err := base64.StdEncoding.DecodeString(clean); err == nil {
			return out, nil
		}
		return base64.RawStdEncoding.DecodeString(clean)
	case "quoted-printable":
		return io.ReadAll(quotedprintable.NewReader(strings.NewReader(string(data))))
	default:
		return data, nil
	}
}

func parseRawHeaderBlock(raw []byte) []bodyfmt.Header {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	out := make([]bodyfmt.Header, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			break
		}
		if (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) && len(out) > 0 {
			out[len(out)-1].Value += " " + strings.TrimSpace(line)
			continue
		}
		i := strings.IndexByte(line, ':')
		if i <= 0 {
			continue
		}
		out = append(out, bodyfmt.Header{Name: line[:i], Value: strings.TrimSpace(line[i+1:])})
	}
	return out
}

func imapPartContentType(part *imap.BodyStructureSinglePart) string {
	mediaType := strings.ToLower(part.Type) + "/" + strings.ToLower(part.Subtype)
	params := map[string]string{}
	for k, v := range part.Params {
		params[strings.ToLower(k)] = v
	}
	if strings.HasPrefix(mediaType, "text/") && params["charset"] == "" {
		params["charset"] = "utf-8"
	}
	if len(params) == 0 {
		return mediaType
	}
	return mime.FormatMediaType(mediaType, params)
}

func (a *adapter) fetchUIDBodyStructureOn(sess *imapSession, ref msgRef) (*imapclient.FetchMessageBuffer, error) {
	selected, err := a.selectFolder(sess, ref.Folder, true)
	if err != nil {
		return nil, err
	}
	if selected.UIDValidity != ref.UIDValidity {
		return nil, domain.Errorf(domain.ErrNotFound, "message reference is no longer valid")
	}
	var set imap.UIDSet
	set.AddNum(imap.UID(ref.UID))
	options := &imap.FetchOptions{UID: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}
	bufs, err := sess.client.Fetch(set, options).Collect()
	if err != nil {
		return nil, normalizeIMAPError(sess.ctx, err)
	}
	for _, buf := range bufs {
		if buf != nil && buf.UID == imap.UID(ref.UID) && buf.BodyStructure != nil {
			return buf, nil
		}
	}
	return nil, domain.Errorf(domain.ErrNotFound, "message not found")
}

func (a *adapter) fetchRawOnSession(sess *imapSession, ref msgRef) ([]byte, error) {
	var set imap.UIDSet
	set.AddNum(imap.UID(ref.UID))
	section := &imap.FetchItemBodySection{Peek: true}
	bufs, err := sess.client.Fetch(set, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return nil, normalizeIMAPError(sess.ctx, err)
	}
	for _, buf := range bufs {
		if buf == nil || buf.UID != imap.UID(ref.UID) {
			continue
		}
		raw := buf.FindBodySection(section)
		if raw == nil {
			return nil, domain.Errorf(domain.ErrNotFound, "message body not found")
		}
		if int64(len(raw)) > maxRawBytes {
			return nil, domain.Errorf(domain.ErrTooLarge, "message exceeds maximum raw size")
		}
		return append([]byte(nil), raw...), nil
	}
	return nil, domain.Errorf(domain.ErrNotFound, "message not found")
}

const (
	maxPartialBodyLeaves   = 512
	maxPartialInlineLeaves = 32
	maxPartialHeaderBytes  = 512 << 10
)

// FetchBody reads BODYSTRUCTURE and fetches only text/HTML body parts plus
// referenced inline images. Messages without ordinary attachments use the
// original raw message so DKIM and MIME fidelity remain intact.
func (a *adapter) FetchBody(ctx context.Context, providerID string) (domain.BodyContent, error) {
	ref, err := decodeProviderID(providerID)
	if err != nil {
		return domain.BodyContent{}, err
	}
	var out domain.BodyContent
	err = a.withIMAPSession(ctx, func(sess *imapSession) error {
		buf, err := a.fetchUIDBodyStructureOn(sess, ref)
		if err != nil {
			return err
		}
		leaves := make([]imapLeaf, 0, 16)
		walkTruncated := false
		buf.BodyStructure.Walk(func(path []int, part imap.BodyStructure) bool {
			if len(leaves) >= maxPartialBodyLeaves {
				walkTruncated = true
				return false
			}
			if _, ok := part.(*imap.BodyStructureMultiPart); ok {
				return true
			}
			single, ok := part.(*imap.BodyStructureSinglePart)
			if !ok {
				return true
			}
			leaf := imapLeaf{path: append([]int(nil), path...), section: sectionString(path), part: single, mediaType: single.MediaType()}
			if disp := single.Disposition(); disp != nil {
				leaf.disposition = strings.ToLower(strings.TrimSpace(disp.Value))
			}
			leaf.filename = single.Filename()
			leaves = append(leaves, leaf)
			return true
		})
		var textLeaf, htmlLeaf *imapLeaf
		var inlineLeaves []*imapLeaf
		var omitted []domain.AttachmentInfo
		var selectedBytes int64
		for i := range leaves {
			leaf := &leaves[i]
			if leaf.part.MessageRFC822 != nil {
				ref := leaf.section + "|" + strings.ToLower(leaf.part.Encoding)
				omitted = append(omitted, domain.AttachmentInfo{Ref: ref, Filename: leaf.filename, ContentType: leaf.mediaType, Size: int64(leaf.part.Size), Inline: leaf.disposition != "attachment"})
				continue
			}
			cid := strings.Trim(strings.TrimSpace(leaf.part.ID), "<>")
			bodyText := (leaf.mediaType == "text/plain" || leaf.mediaType == "text/html") &&
				leaf.disposition != "attachment" && strings.TrimSpace(leaf.filename) == ""
			if bodyText {
				switch leaf.mediaType {
				case "text/plain":
					if textLeaf == nil {
						textLeaf = leaf
					}
				case "text/html":
					if htmlLeaf == nil {
						htmlLeaf = leaf
					}
				}
				continue
			}
			if strings.HasPrefix(leaf.mediaType, "image/") && cid != "" && leaf.disposition != "attachment" {
				if len(inlineLeaves) < maxPartialInlineLeaves && selectedBytes+int64(leaf.part.Size) <= maxRawBytes {
					selectedBytes += int64(leaf.part.Size)
					inlineLeaves = append(inlineLeaves, leaf)
				} else {
					ref := leaf.section + "|" + strings.ToLower(leaf.part.Encoding)
					omitted = append(omitted, domain.AttachmentInfo{Ref: ref, Filename: leaf.filename, ContentType: leaf.mediaType, Size: int64(leaf.part.Size), Inline: true})
				}
				continue
			}
			if leaf.disposition == "attachment" || strings.TrimSpace(leaf.filename) != "" || cid != "" || !strings.HasPrefix(leaf.mediaType, "text/") {
				ref := leaf.section + "|" + strings.ToLower(leaf.part.Encoding)
				omitted = append(omitted, domain.AttachmentInfo{
					Ref: ref, Filename: leaf.filename, ContentType: leaf.mediaType,
					Size: int64(leaf.part.Size), Inline: leaf.disposition != "attachment" && cid != "",
				})
			}
		}
		if len(omitted) == 0 || walkTruncated {
			raw, rerr := a.fetchRawOnSession(sess, ref)
			if rerr != nil {
				return rerr
			}
			out = domain.BodyContent{Raw: raw, Complete: true}
			return nil
		}
		// Only fetch the selected body parts and inline image parts.
		// selectedBytes already covers inline leaves; account for the text/HTML
		// body leaves and the header section before issuing the FETCH.
		for _, leaf := range []*imapLeaf{textLeaf, htmlLeaf} {
			if leaf != nil {
				selectedBytes += int64(leaf.part.Size)
			}
		}
		if selectedBytes > maxRawBytes {
			return domain.Errorf(domain.ErrUnavailable, "message body parts exceed size limit")
		}
		headerSection := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true}
		sections := []*imap.FetchItemBodySection{headerSection}
		sectionByPath := map[string]*imap.FetchItemBodySection{}
		for _, leaf := range append([]*imapLeaf{textLeaf, htmlLeaf}, inlineLeaves...) {
			if leaf == nil {
				continue
			}
			sec := &imap.FetchItemBodySection{Part: leaf.path, Peek: true}
			sections = append(sections, sec)
			sectionByPath[leaf.section] = sec
		}
		var set imap.UIDSet
		set.AddNum(imap.UID(ref.UID))
		collected, ferr := sess.client.Fetch(set, &imap.FetchOptions{UID: true, BodySection: sections}).Collect()
		if ferr != nil {
			return normalizeIMAPError(sess.ctx, ferr)
		}
		var target *imapclient.FetchMessageBuffer
		for _, b := range collected {
			if b != nil && b.UID == imap.UID(ref.UID) {
				target = b
				break
			}
		}
		if target == nil {
			return domain.Errorf(domain.ErrNotFound, "message not found")
		}
		headerRaw := target.FindBodySection(headerSection)
		var collectedBytes int64
		for _, sec := range sections {
			if data := target.FindBodySection(sec); data != nil {
				collectedBytes += int64(len(data))
			}
		}
		if collectedBytes > maxRawBytes+maxPartialHeaderBytes {
			return domain.Errorf(domain.ErrUnavailable, "message body parts exceed size limit")
		}
		bodyParts := make([]bodyfmt.Part, 0, 2)
		addText := func(leaf *imapLeaf) {
			if leaf == nil {
				return
			}
			sec := sectionByPath[leaf.section]
			data := target.FindBodySection(sec)
			if data == nil {
				return
			}
			bodyParts = append(bodyParts, bodyfmt.Part{
				ContentType: imapPartContentType(leaf.part), Encoding: leaf.part.Encoding,
				Data: append([]byte(nil), data...),
			})
		}
		addText(textLeaf)
		addText(htmlLeaf)
		if len(bodyParts) == 0 {
			bodyParts = append(bodyParts, bodyfmt.Part{ContentType: "text/plain; charset=utf-8", EncodeBase64: true})
		}
		var bodyEntity []byte
		if len(bodyParts) == 1 {
			bodyEntity = bodyfmt.SinglePart(bodyParts[0])
		} else {
			bodyEntity = bodyfmt.Entity("alternative", bodyParts...)
		}
		if len(inlineLeaves) > 0 {
			entities := [][]byte{bodyEntity}
			for _, leaf := range inlineLeaves {
				sec := sectionByPath[leaf.section]
				data := target.FindBodySection(sec)
				if data == nil {
					continue
				}
				entities = append(entities, bodyfmt.SinglePart(bodyfmt.Part{
					ContentType: imapPartContentType(leaf.part),
					ContentID:   strings.Trim(strings.TrimSpace(leaf.part.ID), "<>"),
					Disposition: "inline", Filename: leaf.filename,
					Encoding: leaf.part.Encoding, Data: append([]byte(nil), data...),
				}))
			}
			if len(entities) > 1 {
				ct, body := bodyfmt.MultipartRaw("related", entities...)
				bodyEntity = []byte("Content-Type: " + ct + "\r\n\r\n" + string(body))
			}
		}
		out = domain.BodyContent{
			Raw:         bodyfmt.Message(parseRawHeaderBlock(headerRaw), bodyEntity),
			Attachments: omitted,
			Complete:    false,
		}
		return nil
	})
	if err != nil {
		return domain.BodyContent{}, err
	}
	return out, nil
}

func (a *adapter) FetchAttachment(ctx context.Context, providerID, partID string) ([]byte, string, error) {
	ref, err := decodeProviderID(providerID)
	if err != nil {
		return nil, "", err
	}
	sectionRaw := partID
	encoding := ""
	if i := strings.LastIndex(partID, "|"); i >= 0 {
		sectionRaw = partID[:i]
		encoding = partID[i+1:]
	}
	path, ok := parseSectionString(sectionRaw)
	if !ok {
		return nil, "", domain.Errorf(domain.ErrNotFound, "attachment not found")
	}
	var decoded []byte
	err = a.withIMAPSession(ctx, func(sess *imapSession) error {
		selected, err := a.selectFolder(sess, ref.Folder, true)
		if err != nil {
			return err
		}
		if selected.UIDValidity != ref.UIDValidity {
			return domain.Errorf(domain.ErrNotFound, "message reference is no longer valid")
		}
		var set imap.UIDSet
		set.AddNum(imap.UID(ref.UID))
		section := &imap.FetchItemBodySection{Part: path, Peek: true}
		bufs, err := sess.client.Fetch(set, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
		if err != nil {
			return normalizeIMAPError(sess.ctx, err)
		}
		for _, buf := range bufs {
			if buf == nil || buf.UID != imap.UID(ref.UID) {
				continue
			}
			data := buf.FindBodySection(section)
			if data == nil {
				return domain.Errorf(domain.ErrNotFound, "attachment not found")
			}
			var derr error
			decoded, derr = decodeIMAPTransfer(data, encoding)
			if derr != nil {
				return domain.Errorf(domain.ErrUnavailable, "attachment decoding failed")
			}
			if int64(len(decoded)) > maxRawBytes {
				return domain.Errorf(domain.ErrTooLarge, "attachment is too large")
			}
			return nil
		}
		return domain.Errorf(domain.ErrNotFound, "attachment not found")
	})
	if err != nil {
		return nil, "", err
	}
	return decoded, "", nil
}

// WatchFolder holds a dedicated connection on the requested folder with
// periodic version probing.
func (a *adapter) WatchFolder(ctx context.Context, folderID string, notify func()) error {
	host := a.imapCfg.Host
	port := a.imapCfg.Port
	return idlewatch.WatchFolder(ctx, idlewatch.Config{
		Host: host, Port: port, TLSMode: a.imapCfg.TLSMode, Username: a.imapCfg.Username,
		Password: a.imapPass, TLSConfig: a.baseTLS,
		Dial: func(c context.Context, network, address string) (net.Conn, error) {
			return a.dialRaw(c, "imap", host, port)
		},
	}, idlewatch.Target{Folder: folderID, ProbeEvery: 15 * time.Second}, notify)
}

// WatchInbox holds a dedicated IDLE connection on INBOX.
func (a *adapter) WatchInbox(ctx context.Context, notify func()) error {
	return a.WatchFolder(ctx, "INBOX", notify)
}
