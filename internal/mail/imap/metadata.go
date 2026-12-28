package imap

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"mime"
	"net/mail"
	"net/textproto"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"

	"mail/internal/domain"
)

type msgRef struct {
	Folder      string `json:"f"`
	UIDValidity uint32 `json:"v"`
	UID         uint32 `json:"u"`
}

func encodeProviderID(folder string, uidValidity uint32, uid imap.UID) string {
	raw, _ := json.Marshal(msgRef{Folder: folder, UIDValidity: uidValidity, UID: uint32(uid)})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeProviderID(id string) (msgRef, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(id))
	if err != nil {
		return msgRef{}, domain.Errorf(domain.ErrNotFound, "message reference not found")
	}
	var ref msgRef
	if err := json.Unmarshal(raw, &ref); err != nil || ref.Folder == "" || ref.UID == 0 {
		return msgRef{}, domain.Errorf(domain.ErrNotFound, "message reference not found")
	}
	return ref, nil
}

func folderID(mailboxID, name string) string {
	return "imf_" + base64.RawURLEncoding.EncodeToString([]byte(mailboxID+"\x00"+name))
}

func (a *adapter) mappedFolder(role domain.FolderRole) string {
	if a.mapping == nil {
		return ""
	}
	return strings.TrimSpace(a.mapping[string(role)])
}

func wellKnownRole(name string, delim rune) domain.FolderRole {
	trimmed := strings.TrimSpace(name)
	if strings.EqualFold(trimmed, "INBOX") {
		return domain.FolderInbox
	}
	leaf := trimmed
	if delim != 0 {
		if idx := strings.LastIndex(trimmed, string(delim)); idx >= 0 && idx+1 < len(trimmed) {
			leaf = trimmed[idx+1:]
		}
	}
	switch strings.ToLower(strings.TrimSpace(leaf)) {
	case "sent", "sent items", "sent messages", "sent mail", "sent emails", "sent e-mails":
		return domain.FolderSent
	case "drafts", "draft":
		return domain.FolderDrafts
	case "trash", "deleted", "deleted items", "deleted messages", "deleted mail", "bin":
		return domain.FolderTrash
	case "junk", "junk email", "junk e-mail", "junk mail", "spam":
		return domain.FolderJunk
	case "archive", "archives":
		return domain.FolderArchive
	}
	return domain.FolderOther
}

func specialUseRole(attrs []imap.MailboxAttr) domain.FolderRole {
	has := func(want imap.MailboxAttr) bool {
		for _, attr := range attrs {
			if strings.EqualFold(string(attr), string(want)) {
				return true
			}
		}
		return false
	}
	switch {
	case has(imap.MailboxAttr("\\Inbox")):
		return domain.FolderInbox
	case has(imap.MailboxAttrSent):
		return domain.FolderSent
	case has(imap.MailboxAttrDrafts):
		return domain.FolderDrafts
	case has(imap.MailboxAttrTrash):
		return domain.FolderTrash
	case has(imap.MailboxAttrJunk):
		return domain.FolderJunk
	case has(imap.MailboxAttrArchive):
		return domain.FolderArchive
	}
	return domain.FolderOther
}

func hasMailboxAttr(attrs []imap.MailboxAttr, want imap.MailboxAttr) bool {
	for _, attr := range attrs {
		if strings.EqualFold(string(attr), string(want)) {
			return true
		}
	}
	return false
}

var rolePriority = []domain.FolderRole{
	domain.FolderInbox,
	domain.FolderSent,
	domain.FolderDrafts,
	domain.FolderTrash,
	domain.FolderJunk,
	domain.FolderArchive,
}

func roleRank(role domain.FolderRole) int {
	switch role {
	case domain.FolderInbox:
		return 0
	case domain.FolderSent:
		return 1
	case domain.FolderDrafts:
		return 2
	case domain.FolderTrash:
		return 3
	case domain.FolderJunk:
		return 4
	case domain.FolderArchive:
		return 5
	default:
		return 6
	}
}

type listedMailbox struct {
	name  string
	delim rune
	attrs []imap.MailboxAttr
	role  domain.FolderRole
}

// buildFolders classifies IMAP LIST entries into roles and deterministic
// folders. Mapping takes precedence, then SPECIAL-USE attributes, then
// well-known names. Counts are filled separately with STATUS.
func (a *adapter) buildFolders(data []*imap.ListData, now time.Time) []domain.Folder {
	entries := make([]listedMailbox, 0, len(data))
	seen := make(map[string]bool, len(data))
	for _, ld := range data {
		if ld == nil {
			continue
		}
		name := ld.Mailbox
		if name == "" || seen[name] {
			continue
		}
		if hasMailboxAttr(ld.Attrs, imap.MailboxAttrNoSelect) || hasMailboxAttr(ld.Attrs, imap.MailboxAttrNonExistent) {
			seen[name] = true
			continue
		}
		seen[name] = true
		entries = append(entries, listedMailbox{name: name, delim: ld.Delim, attrs: ld.Attrs})
	}
	if len(entries) == 0 {
		return []domain.Folder{}
	}

	findFolder := func(want string) int {
		for i := range entries {
			if entries[i].name == want {
				return i
			}
		}
		if strings.EqualFold(want, "INBOX") {
			for i := range entries {
				if strings.EqualFold(entries[i].name, "INBOX") {
					return i
				}
			}
		}
		return -1
	}

	usedRole := make(map[domain.FolderRole]bool)
	// Phase 1: explicit folder mapping (role -> provider folder id).
	for _, role := range rolePriority {
		want := a.mappedFolder(role)
		if want == "" || usedRole[role] {
			continue
		}
		if idx := findFolder(want); idx >= 0 && entries[idx].role == "" {
			entries[idx].role = role
			usedRole[role] = true
		}
	}

	order := make([]int, len(entries))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := entries[order[i]].name, entries[order[j]].name
		la, lb := strings.ToLower(a), strings.ToLower(b)
		if la != lb {
			return la < lb
		}
		return a < b
	})

	// Phase 2: SPECIAL-USE attributes exposed by the server.
	for _, idx := range order {
		if entries[idx].role != "" {
			continue
		}
		role := specialUseRole(entries[idx].attrs)
		if role != domain.FolderOther && !usedRole[role] {
			entries[idx].role = role
			usedRole[role] = true
		}
	}

	// Phase 3: well-known mailbox names.
	for _, idx := range order {
		if entries[idx].role != "" {
			continue
		}
		role := wellKnownRole(entries[idx].name, entries[idx].delim)
		if role != domain.FolderOther && !usedRole[role] {
			entries[idx].role = role
			usedRole[role] = true
		}
	}
	for i := range entries {
		if entries[i].role == "" {
			entries[i].role = domain.FolderOther
		}
	}

	folders := make([]domain.Folder, 0, len(entries))
	for i := range entries {
		e := entries[i]
		parentID := ""
		if e.delim != 0 {
			if idx := strings.LastIndex(e.name, string(e.delim)); idx > 0 {
				parentName := e.name[:idx]
				if parentName != "" {
					parentID = folderID(a.mailboxID, parentName)
				}
			}
		}
		folders = append(folders, domain.Folder{
			ID:         folderID(a.mailboxID, e.name),
			MailboxID:  a.mailboxID,
			ProviderID: e.name,
			Name:       e.name,
			ParentID:   parentID,
			Role:       e.role,
			UpdatedAt:  now,
		})
	}
	sort.SliceStable(folders, func(i, j int) bool {
		ri, rj := roleRank(folders[i].Role), roleRank(folders[j].Role)
		if ri != rj {
			return ri < rj
		}
		li, lj := strings.ToLower(folders[i].Name), strings.ToLower(folders[j].Name)
		if li != lj {
			return li < lj
		}
		return folders[i].Name < folders[j].Name
	})
	for i := range folders {
		folders[i].SortOrder = i
	}
	return folders
}

// folderRoleFromName resolves a folder role without server attributes, for
// metadata-only classification (for example Junk membership).
func (a *adapter) folderRoleFromName(name string) domain.FolderRole {
	for _, role := range rolePriority {
		if want := a.mappedFolder(role); want != "" && want == name {
			return role
		}
	}
	return wellKnownRole(name, '/')
}

func (a *adapter) isJunkFolder(name string) bool {
	if mapped := a.mappedFolder(domain.FolderJunk); mapped != "" {
		return name == mapped
	}
	return a.folderRoleFromName(name) == domain.FolderJunk
}

const maxMetadataHeaderBytes = 256 << 10

func headerSectionSpec() *imap.FetchItemBodySection {
	return &imap.FetchItemBodySection{
		Specifier: imap.PartSpecifierHeader,
		Peek:      true,
	}
}

func metadataFetchOptions() *imap.FetchOptions {
	section := headerSectionSpec()
	return &imap.FetchOptions{
		UID:           true,
		Envelope:      true,
		Flags:         true,
		InternalDate:  true,
		RFC822Size:    true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		BodySection:   []*imap.FetchItemBodySection{section},
	}
}

func (a *adapter) wordDecoder() *mime.WordDecoder {
	return &mime.WordDecoder{CharsetReader: charset.Reader}
}

func (a *adapter) decodeHeaderText(value string) string {
	if value == "" {
		return ""
	}
	decoded, err := a.wordDecoder().DecodeHeader(value)
	if err != nil {
		return value
	}
	return decoded
}

func parseHeaderBlock(raw []byte) textproto.MIMEHeader {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	reader := textproto.NewReader(bufio.NewReader(bytes.NewReader(raw)))
	header, err := reader.ReadMIMEHeader()
	if len(header) == 0 {
		if err != nil {
			return nil
		}
		return nil
	}
	return header
}

// extractListID implements RFC 2919 identifier extraction: display phrases
// and angle brackets are removed, malformed values yield an empty string, and
// the identifier is lowercased like the rest of the application's list IDs.
func extractListID(value string) string {
	v := strings.TrimSpace(value)
	if v == "" {
		return ""
	}
	if i := strings.IndexByte(v, '<'); i >= 0 {
		if strings.Contains(v[:i], ">") {
			return ""
		}
		rest := v[i+1:]
		j := strings.IndexByte(rest, '>')
		if j < 0 {
			return ""
		}
		inner := strings.TrimSpace(rest[:j])
		tail := strings.TrimSpace(rest[j+1:])
		if tail != "" || inner == "" || strings.ContainsAny(inner, "<> \t\r\n") {
			return ""
		}
		return strings.ToLower(inner)
	}
	if strings.ContainsAny(v, "<> \t\r\n") {
		return ""
	}
	return strings.ToLower(v)
}

func imapAddressToDomain(addr imap.Address) (domain.Address, bool) {
	if addr.IsGroupStart() || addr.IsGroupEnd() {
		return domain.Address{}, false
	}
	email := strings.TrimSpace(addr.Addr())
	if email == "" {
		return domain.Address{}, false
	}
	return domain.Address{Name: strings.TrimSpace(addr.Name), Email: email}, true
}

func imapAddressesToDomain(addrs []imap.Address) []domain.Address {
	if len(addrs) == 0 {
		return nil
	}
	out := make([]domain.Address, 0, len(addrs))
	for _, addr := range addrs {
		if d, ok := imapAddressToDomain(addr); ok {
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (a *adapter) headerAddresses(headers textproto.MIMEHeader, name string) []domain.Address {
	if headers == nil {
		return nil
	}
	raw := strings.TrimSpace(headers.Get(name))
	if raw == "" {
		return nil
	}
	parsed, err := mail.ParseAddressList(a.decodeHeaderText(raw))
	if err != nil {
		return nil
	}
	out := make([]domain.Address, 0, len(parsed))
	for _, addr := range parsed {
		email := strings.TrimSpace(addr.Address)
		if email == "" {
			continue
		}
		out = append(out, domain.Address{Name: strings.TrimSpace(addr.Name), Email: email})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func hasAttachmentsFromStructure(bs imap.BodyStructure) bool {
	if bs == nil {
		return false
	}
	found := false
	bs.Walk(func(_ []int, part imap.BodyStructure) bool {
		single, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		disp := single.Disposition()
		dispValue := ""
		if disp != nil {
			dispValue = strings.ToLower(strings.TrimSpace(disp.Value))
		}
		if dispValue == "attachment" {
			found = true
			return false
		}
		if single.Filename() != "" && dispValue != "inline" {
			found = true
			return false
		}
		return false
	})
	return found
}

func hasAttachmentsFromHeaders(headers textproto.MIMEHeader) bool {
	if headers == nil {
		return false
	}
	if raw := strings.TrimSpace(headers.Get("Content-Type")); raw != "" {
		if mt, _, err := mime.ParseMediaType(raw); err == nil && strings.EqualFold(mt, "multipart/mixed") {
			return true
		}
	}
	if raw := strings.TrimSpace(headers.Get("Content-Disposition")); raw != "" {
		if disp, _, err := mime.ParseMediaType(raw); err == nil && strings.EqualFold(disp, "attachment") {
			return true
		}
	}
	return false
}

func (a *adapter) metaFromBuffer(folder string, uidValidity uint32, buf *imapclient.FetchMessageBuffer, fallbackNow time.Time) domain.MessageMeta {
	meta := domain.MessageMeta{
		MailboxID:  a.mailboxID,
		ProviderID: encodeProviderID(folder, uidValidity, buf.UID),
		FolderIDs:  []string{folder},
	}
	meta.ID = domain.MessageID(a.mailboxID, meta.ProviderID)

	var headers textproto.MIMEHeader
	if section := headerSectionSpec(); section != nil {
		if raw := buf.FindBodySection(section); len(raw) > 0 {
			if len(raw) > maxMetadataHeaderBytes {
				raw = raw[:maxMetadataHeaderBytes]
			}
			meta.RawHeaders = append([]byte(nil), raw...)
			headers = parseHeaderBlock(raw)
		}
	}

	env := buf.Envelope
	if env != nil {
		meta.Subject = env.Subject
		if addrs := imapAddressesToDomain(env.From); len(addrs) > 0 {
			meta.FromName = addrs[0].Name
			meta.FromAddress = addrs[0].Email
		}
		meta.To = imapAddressesToDomain(env.To)
		meta.Cc = imapAddressesToDomain(env.Cc)
		meta.DateHeader = env.Date.UTC()
	}
	if meta.Subject == "" && headers != nil {
		if raw := strings.TrimSpace(headers.Get("Subject")); raw != "" {
			meta.Subject = a.decodeHeaderText(raw)
		}
	}
	if meta.FromAddress == "" && headers != nil {
		if addrs := a.headerAddresses(headers, "From"); len(addrs) > 0 {
			meta.FromName = addrs[0].Name
			meta.FromAddress = addrs[0].Email
		}
	}
	if len(meta.To) == 0 && headers != nil {
		meta.To = a.headerAddresses(headers, "To")
	}
	if len(meta.Cc) == 0 && headers != nil {
		meta.Cc = a.headerAddresses(headers, "Cc")
	}

	headerHasReplyTo := false
	if headers != nil {
		if raw := strings.TrimSpace(headers.Get("Reply-To")); raw != "" {
			headerHasReplyTo = true
			if addrs := a.headerAddresses(headers, "Reply-To"); len(addrs) > 0 {
				meta.ReplyTo = addrs[0].Email
			}
		}
	}
	if meta.ReplyTo == "" && !headerHasReplyTo && env != nil {
		// Some servers default ENVELOPE Reply-To to From when the header is
		// absent. Only use the envelope value when the header block was not
		// available, or when Reply-To clearly differs from From.
		replyAddrs := imapAddressesToDomain(env.ReplyTo)
		if len(replyAddrs) > 0 {
			fromAddrs := imapAddressesToDomain(env.From)
			if headers == nil || len(fromAddrs) == 0 || !strings.EqualFold(replyAddrs[0].Email, fromAddrs[0].Email) {
				meta.ReplyTo = replyAddrs[0].Email
			}
		}
	}

	if headers != nil {
		meta.ListID = extractListID(headers.Get("List-ID"))
		meta.MessageIDHeader = strings.TrimSpace(headers.Get("Message-ID"))
		meta.InReplyToHeader = strings.TrimSpace(headers.Get("In-Reply-To"))
		meta.ReferencesHeader = strings.TrimSpace(headers.Get("References"))
	}
	if meta.DateHeader.IsZero() && headers != nil {
		if raw := strings.TrimSpace(headers.Get("Date")); raw != "" {
			if t, err := mail.ParseDate(raw); err == nil {
				meta.DateHeader = t.UTC()
			}
		}
	}

	if !buf.InternalDate.IsZero() {
		meta.ReceivedAt = buf.InternalDate.UTC()
	} else if !fallbackNow.IsZero() {
		meta.ReceivedAt = fallbackNow.UTC()
	} else {
		meta.ReceivedAt = time.Now().UTC()
	}

	// Unread defaults to true and is cleared only by \Seen.
	meta.Unread = true
	for _, flag := range buf.Flags {
		switch flag {
		case imap.FlagSeen:
			meta.Unread = false
		case imap.FlagFlagged:
			meta.Flagged = true
		}
	}
	meta.Junk = a.isJunkFolder(folder)
	meta.Phishing = false
	if buf.BodyStructure != nil {
		meta.HasAttachments = hasAttachmentsFromStructure(buf.BodyStructure)
	} else {
		meta.HasAttachments = hasAttachmentsFromHeaders(headers)
	}
	meta.Size = buf.RFC822Size
	return meta
}
