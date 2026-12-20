// Package bodyfmt builds reduced RFC 5322 messages that carry display headers
// and body MIME parts without attachment payloads.
package bodyfmt

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"mime"
	"net/textproto"
	"strings"
)

// Header is one raw message header field.
type Header struct {
	Name  string
	Value string
}

// Part describes one MIME entity. Data is the decoded payload when
// EncodeBase64 is true, or the transfer-encoded payload already present on the
// wire when false (used by the IMAP section fetch path).
type Part struct {
	ContentType  string
	ContentID    string
	Disposition  string
	Filename     string
	Encoding     string
	Data         []byte
	EncodeBase64 bool
}

func cleanHeaderValue(v string) string {
	v = strings.ReplaceAll(v, "\r", " ")
	v = strings.ReplaceAll(v, "\n", " ")
	return strings.TrimSpace(v)
}

// BaseHeaders drops headers that describe the original MIME structure so the
// reduced message can supply its own.
func BaseHeaders(in []Header) []Header {
	out := make([]Header, 0, len(in))
	for _, h := range in {
		name := strings.ToLower(strings.TrimSpace(h.Name))
		switch name {
		case "", "content-type", "content-transfer-encoding", "mime-version",
			"content-disposition", "content-id", "content-length":
			continue
		}
		if cleanHeaderValue(h.Value) == "" {
			continue
		}
		out = append(out, Header{Name: h.Name, Value: cleanHeaderValue(h.Value)})
	}
	return out
}

func base64Lines(data []byte) []byte {
	enc := base64.StdEncoding.EncodeToString(data)
	var b bytes.Buffer
	for len(enc) > 76 {
		b.WriteString(enc[:76])
		b.WriteString("\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc)
	b.WriteString("\r\n")
	return b.Bytes()
}

// SinglePart renders one MIME entity including its content headers.
func SinglePart(p Part) []byte {
	var b bytes.Buffer
	ct := strings.TrimSpace(p.ContentType)
	if ct == "" {
		ct = "text/plain; charset=utf-8"
	}
	b.WriteString("Content-Type: " + ct + "\r\n")
	encoding := strings.TrimSpace(p.Encoding)
	if p.EncodeBase64 {
		encoding = "base64"
	}
	if encoding == "" {
		encoding = "7bit"
	}
	b.WriteString("Content-Transfer-Encoding: " + encoding + "\r\n")
	if cid := strings.Trim(strings.TrimSpace(p.ContentID), "<>"); cid != "" {
		b.WriteString("Content-ID: <" + cid + ">\r\n")
	}
	disp := strings.TrimSpace(p.Disposition)
	if disp == "" && p.Filename != "" {
		disp = "attachment"
	}
	if disp != "" {
		if p.Filename != "" {
			b.WriteString("Content-Disposition: " + mime.FormatMediaType(disp, map[string]string{"filename": p.Filename}) + "\r\n")
		} else {
			b.WriteString("Content-Disposition: " + disp + "\r\n")
		}
	}
	b.WriteString("\r\n")
	if p.EncodeBase64 {
		b.Write(base64Lines(p.Data))
	} else {
		b.Write(p.Data)
	}
	return b.Bytes()
}

// Message attaches filtered base headers and MIME-Version to an entity.
func Message(baseHeaders []Header, entity []byte) []byte {
	var b bytes.Buffer
	for _, h := range BaseHeaders(baseHeaders) {
		b.WriteString(h.Name)
		b.WriteString(": ")
		b.WriteString(h.Value)
		b.WriteString("\r\n")
	}
	b.WriteString("MIME-Version: 1.0\r\n")
	b.Write(entity)
	return b.Bytes()
}

func newBoundary() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "mail-boundary-fallback"
	}
	return "mb_" + hex.EncodeToString(buf[:])
}

// Multipart renders a multipart body and returns its Content-Type value.
func Multipart(subtype string, parts ...Part) (string, []byte) {
	if strings.TrimSpace(subtype) == "" {
		subtype = "mixed"
	}
	boundary := newBoundary()
	var b bytes.Buffer
	for _, p := range parts {
		b.WriteString("--" + boundary + "\r\n")
		b.Write(SinglePart(p))
		b.WriteString("\r\n")
	}
	b.WriteString("--" + boundary + "--\r\n")
	return "multipart/" + subtype + "; boundary=\"" + boundary + "\"", b.Bytes()
}

// MultipartRaw joins pre-rendered MIME entities (each including its own
// content headers) under a new multipart boundary.
func MultipartRaw(subtype string, entities ...[]byte) (string, []byte) {
	if strings.TrimSpace(subtype) == "" {
		subtype = "mixed"
	}
	boundary := newBoundary()
	var b bytes.Buffer
	for _, entity := range entities {
		b.WriteString("--" + boundary + "\r\n")
		b.Write(entity)
		b.WriteString("\r\n")
	}
	b.WriteString("--" + boundary + "--\r\n")
	return "multipart/" + subtype + "; boundary=\"" + boundary + "\"", b.Bytes()
}

// Entity renders a complete MIME entity (Content-Type header plus body) for
// nesting inside another multipart. A single part is returned as-is when
// single is non-nil.
func Entity(subtype string, parts ...Part) []byte {
	ct, body := Multipart(subtype, parts...)
	var b bytes.Buffer
	b.WriteString("Content-Type: " + ct + "\r\n\r\n")
	b.Write(body)
	return b.Bytes()
}

// FormatDisposition is exported for providers that build headers directly.
func FormatDisposition(value, filename string) string {
	if filename == "" {
		return value
	}
	return mime.FormatMediaType(value, map[string]string{"filename": filename})
}

// MIMEHeader converts a part to a net/textproto header for callers that need
// to add custom headers.
func MIMEHeader(p Part) textproto.MIMEHeader {
	h := textproto.MIMEHeader{}
	ct := p.ContentType
	if ct == "" {
		ct = "text/plain; charset=utf-8"
	}
	h.Set("Content-Type", ct)
	enc := p.Encoding
	if p.EncodeBase64 {
		enc = "base64"
	}
	if enc == "" {
		enc = "7bit"
	}
	h.Set("Content-Transfer-Encoding", enc)
	return h
}
