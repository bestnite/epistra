package reader

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
)

func TestPostOneClickSemantics(t *testing.T) {
	var mu sync.Mutex
	var gotMethod, gotCT, gotBody, gotCookie, gotReferer, gotAuth string
	otherHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/unsub":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			gotMethod = r.Method
			gotCT = r.Header.Get("Content-Type")
			gotBody = string(body)
			gotCookie = r.Header.Get("Cookie")
			gotReferer = r.Header.Get("Referer")
			gotAuth = r.Header.Get("Authorization")
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>response must not be rendered</html>"))
		case "/redirect":
			http.Redirect(w, r, "/other", http.StatusFound)
		case "/other":
			mu.Lock()
			otherHits++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case "/busy":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/down":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/gone":
			w.WriteHeader(http.StatusGone)
		}
	}))
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse(srv.URL)
	jar.SetCookies(u, []*http.Cookie{{Name: "mail_session", Value: "secret"}})
	client := &http.Client{Jar: jar}

	status, retryable, err := PostOneClick(context.Background(), client, srv.URL+"/unsub?token=abc")
	if err != nil || status != 200 || retryable {
		t.Fatalf("PostOneClick = status %d retryable %v err %v", status, retryable, err)
	}
	mu.Lock()
	if gotMethod != http.MethodPost || gotCT != "application/x-www-form-urlencoded" || gotBody != "List-Unsubscribe=One-Click" {
		t.Errorf("request = %s ct=%q body=%q", gotMethod, gotCT, gotBody)
	}
	if gotCookie != "" || gotReferer != "" || gotAuth != "" {
		t.Errorf("leaked headers cookie=%q referer=%q auth=%q", gotCookie, gotReferer, gotAuth)
	}
	mu.Unlock()

	// Redirects are not followed.
	status, retryable, err = PostOneClick(context.Background(), client, srv.URL+"/redirect")
	if err != nil || status != http.StatusFound || retryable {
		t.Errorf("redirect = status %d retryable %v err %v", status, retryable, err)
	}
	mu.Lock()
	if otherHits != 0 {
		t.Errorf("PostOneClick followed redirect (%d hits)", otherHits)
	}
	mu.Unlock()

	// Retryable classification for statuses (never auto-retried by reader).
	for _, tc := range []struct {
		path  string
		code  int
		retry bool
	}{
		{"/busy", 429, true},
		{"/down", 503, true},
		{"/gone", 410, false},
	} {
		status, retryable, err = PostOneClick(context.Background(), client, srv.URL+tc.path)
		if err != nil || status != tc.code || retryable != tc.retry {
			t.Errorf("%s = status %d retryable %v err %v, want %d/%v", tc.path, status, retryable, err, tc.code, tc.retry)
		}
	}
}

func TestPostOneClickNilClient(t *testing.T) {
	if _, _, err := PostOneClick(context.Background(), nil, "https://example.com"); err == nil {
		t.Errorf("nil client should error")
	}
}
