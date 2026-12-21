package api

import (
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// minGzipBytes keeps tiny responses (errors, no-content bodies, small JSON
// envelopes) out of the compressor, where gzip framing would grow the payload.
const minGzipBytes = 512

// gzipWriterPool reuses compressors across requests. gzip.Writer retains the
// destination writer until Reset, so writers are reset before returning them.
var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

// compressionMiddleware negotiates gzip for compressible responses. It is the
// outermost response wrapper so recovery middleware and handlers all write
// through the same buffered/streaming writer and cache headers see one Vary
// decision.
func compressionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || r.Header.Get("Range") != "" ||
			isUpgradeRequest(r) || requestNoTransform(r) {
			next.ServeHTTP(w, r)
			return
		}
		cw := &compressionWriter{
			w:           w,
			acceptsGzip: acceptsGzip(r.Header),
		}
		defer func() {
			if rec := recover(); rec != nil {
				cw.abort()
				panic(rec)
			}
			cw.close()
		}()
		next.ServeHTTP(cw, r)
	})
}

// compressionWriter defers the status line until it can decide whether the
// response will be compressed. Body bytes below minGzipBytes are buffered;
// once the threshold is crossed the headers are sent with Content-Encoding:
// gzip and subsequent writes stream through the compressor. A response that
// never crosses the threshold is flushed with its original length.
//
// Streams that explicitly Flush before the threshold (SSE, streaming MCP
// responses) switch to identity encoding so bytes are not held back.
type compressionWriter struct {
	w           http.ResponseWriter
	status      int
	decided     bool
	compress    bool
	acceptsGzip bool
	buf         []byte
	gz          *gzip.Writer
}

func (cw *compressionWriter) Header() http.Header {
	return cw.w.Header()
}

func (cw *compressionWriter) WriteHeader(status int) {
	if status >= 100 && status < 200 {
		cw.w.WriteHeader(status)
		return
	}
	if cw.status != 0 {
		return
	}
	cw.status = status
}

func (cw *compressionWriter) Write(p []byte) (int, error) {
	if !cw.decided {
		if cw.status == 0 {
			cw.status = http.StatusOK
		}
		if !responseHasBody(cw.status) {
			return 0, http.ErrBodyNotAllowed
		}
		ct := cw.contentType(p)
		if !cw.acceptsGzip || !cw.canCompress(ct) {
			if err := cw.decideIdentity(ct, false); err != nil {
				return 0, err
			}
			return cw.w.Write(p)
		}
		if len(cw.buf)+len(p) < minGzipBytes {
			cw.buf = append(cw.buf, p...)
			return len(p), nil
		}
		cw.startGzip(ct)
		if len(cw.buf) > 0 {
			if _, err := cw.gz.Write(cw.buf); err != nil {
				return 0, err
			}
			cw.buf = nil
		}
		return cw.gz.Write(p)
	}
	if cw.compress {
		return cw.gz.Write(p)
	}
	return cw.w.Write(p)
}

// Flush preserves streaming responses. Once compression is active it flushes
// the gzip block before the underlying writer; undecided responses are sent as
// identity rather than waiting for the size threshold.
func (cw *compressionWriter) Flush() {
	if !cw.decided {
		if cw.status == 0 {
			cw.status = http.StatusOK
		}
		if responseHasBody(cw.status) {
			_ = cw.decideIdentity(cw.contentType(nil), false)
		} else {
			cw.writeStatusOnly()
		}
	} else if cw.compress && cw.gz != nil {
		_ = cw.gz.Flush()
	}
	if f, ok := cw.w.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (cw *compressionWriter) Unwrap() http.ResponseWriter {
	return cw.w
}

func (cw *compressionWriter) abort() {
	if cw.gz != nil {
		cw.gz.Reset(io.Discard)
		gzipWriterPool.Put(cw.gz)
		cw.gz = nil
	}
	cw.buf = nil
}

func (cw *compressionWriter) close() {
	if !cw.decided {
		if cw.status == 0 {
			cw.status = http.StatusOK
		}
		if !responseHasBody(cw.status) {
			cw.writeStatusOnly()
		} else {
			_ = cw.decideIdentity(cw.contentType(nil), true)
		}
		return
	}
	if cw.compress && cw.gz != nil {
		_ = cw.gz.Close()
		cw.gz.Reset(io.Discard)
		gzipWriterPool.Put(cw.gz)
		cw.gz = nil
	}
}

func (cw *compressionWriter) writeStatusOnly() {
	cw.decided = true
	cw.w.WriteHeader(cw.status)
}

// contentType returns the response Content-Type, sniffing buffered/first-chunk
// bytes when the handler did not set one.
func (cw *compressionWriter) contentType(next []byte) string {
	if ct := cw.w.Header().Get("Content-Type"); ct != "" {
		return ct
	}
	sample := make([]byte, 0, minGzipBytes)
	if len(cw.buf) > 0 {
		n := len(cw.buf)
		if n > minGzipBytes {
			n = minGzipBytes
		}
		sample = append(sample, cw.buf[:n]...)
	}
	if len(sample) < minGzipBytes && len(next) > 0 {
		take := minGzipBytes - len(sample)
		if take > len(next) {
			take = len(next)
		}
		sample = append(sample, next[:take]...)
	}
	if len(sample) == 0 {
		return ""
	}
	return http.DetectContentType(sample)
}

func (cw *compressionWriter) canCompress(contentType string) bool {
	if !cw.acceptsGzip || !compressibleContentType(contentType) {
		return false
	}
	h := cw.w.Header()
	if h.Get("Content-Encoding") != "" || h.Get("Content-Range") != "" {
		return false
	}
	if headerHasToken(h.Get("Cache-Control"), "no-transform") {
		return false
	}
	return true
}

// decideIdentity writes the status line and any buffered bytes unchanged. The
// response advertises Vary: Accept-Encoding for compressible types even when
// this client did not request gzip, so shared caches keep representations
// apart. Content-Length is only synthesized on final close, where no further
// writes can arrive.
func (cw *compressionWriter) decideIdentity(contentType string, final bool) error {
	if cw.decided {
		return nil
	}
	cw.decided = true
	h := cw.w.Header()
	if contentType != "" && h.Get("Content-Type") == "" {
		h.Set("Content-Type", contentType)
	}
	if responseHasBody(cw.status) {
		if compressibleContentType(h.Get("Content-Type")) {
			addVaryAcceptEncoding(h)
		}
		if final && h.Get("Content-Length") == "" && len(cw.buf) > 0 {
			h.Set("Content-Length", strconv.Itoa(len(cw.buf)))
		}
	}
	cw.w.WriteHeader(cw.status)
	if len(cw.buf) > 0 {
		_, err := cw.w.Write(cw.buf)
		cw.buf = nil
		return err
	}
	return nil
}

func (cw *compressionWriter) startGzip(contentType string) {
	cw.decided = true
	cw.compress = true
	h := cw.w.Header()
	if contentType != "" && h.Get("Content-Type") == "" {
		h.Set("Content-Type", contentType)
	}
	// Byte ranges are served identity-only; the compressed representation has
	// no range mapping, so drop range metadata and the pre-compression length.
	h.Del("Content-Length")
	h.Del("Accept-Ranges")
	addVaryAcceptEncoding(h)
	h.Set("Content-Encoding", "gzip")
	cw.w.WriteHeader(cw.status)
	zw := gzipWriterPool.Get().(*gzip.Writer)
	zw.Reset(cw.w)
	cw.gz = zw
}

func responseHasBody(status int) bool {
	return status >= 200 && status != http.StatusNoContent && status != http.StatusNotModified
}

func addVaryAcceptEncoding(h http.Header) {
	for _, value := range h.Values("Vary") {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part == "*" || strings.EqualFold(part, "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

func acceptsGzip(h http.Header) bool {
	values := h.Values("Accept-Encoding")
	if len(values) == 0 {
		return false
	}
	gzipQ := -1.0
	wildcardQ := -1.0
	explicit := false
	for _, value := range values {
		for _, item := range strings.Split(value, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			parts := strings.Split(item, ";")
			coding := strings.ToLower(strings.TrimSpace(parts[0]))
			q := 1.0
			for _, param := range parts[1:] {
				param = strings.TrimSpace(param)
				if len(param) < 2 || (param[0] != 'q' && param[0] != 'Q') || param[1] != '=' {
					continue
				}
				parsed, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64)
				if err != nil {
					q = 0
					break
				}
				if parsed < 0 {
					parsed = 0
				}
				if parsed > 1 {
					parsed = 1
				}
				q = parsed
				break
			}
			switch coding {
			case "gzip", "x-gzip":
				if !explicit || q > gzipQ {
					gzipQ = q
				}
				explicit = true
			case "*":
				if q > wildcardQ {
					wildcardQ = q
				}
			}
		}
	}
	if explicit {
		return gzipQ > 0
	}
	return wildcardQ > 0
}

func compressibleContentType(contentType string) bool {
	if contentType == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0])
	}
	mediaType = strings.ToLower(mediaType)
	switch {
	case mediaType == "text/event-stream":
		return false
	case strings.HasPrefix(mediaType, "text/"):
		return true
	case mediaType == "application/json", mediaType == "application/javascript",
		mediaType == "application/x-javascript", mediaType == "application/xml",
		mediaType == "application/xhtml+xml", mediaType == "application/rss+xml",
		mediaType == "application/atom+xml", mediaType == "application/x-www-form-urlencoded":
		return true
	case strings.HasSuffix(mediaType, "+json"), strings.HasSuffix(mediaType, "+xml"):
		return true
	default:
		return false
	}
}

func isUpgradeRequest(r *http.Request) bool {
	if r.Header.Get("Upgrade") != "" {
		return true
	}
	return headerHasToken(r.Header.Get("Connection"), "upgrade")
}

func requestNoTransform(r *http.Request) bool {
	return headerHasToken(r.Header.Get("Cache-Control"), "no-transform")
}

func headerHasToken(value, token string) bool {
	for _, part := range strings.Split(value, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}
