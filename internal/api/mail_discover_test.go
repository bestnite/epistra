package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

type fakeDiscoveryResolver struct {
	mx     map[string][]*net.MX
	srv    map[string][]*net.SRV // key: _service._tcp.domain
	hosts  map[string][]string
	looked []string
}

func (f *fakeDiscoveryResolver) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	f.looked = append(f.looked, "mx:"+name)
	if records, ok := f.mx[name]; ok {
		return records, nil
	}
	return nil, errors.New("no mx")
}

func (f *fakeDiscoveryResolver) LookupSRV(_ context.Context, service, proto, name string) (string, []*net.SRV, error) {
	key := "_" + service + "._" + proto + "." + name
	f.looked = append(f.looked, "srv:"+key)
	if records, ok := f.srv[key]; ok {
		return "", records, nil
	}
	return "", nil, errors.New("no srv")
}

func (f *fakeDiscoveryResolver) LookupHost(_ context.Context, host string) ([]string, error) {
	f.looked = append(f.looked, "host:"+host)
	if addrs, ok := f.hosts[host]; ok {
		return addrs, nil
	}
	return nil, errors.New("no host")
}

type fakeDiscoveryHTTP struct {
	pages map[string]string
	seen  []string
}

func (f *fakeDiscoveryHTTP) Do(req *http.Request) (*http.Response, error) {
	key := req.URL.String()
	f.seen = append(f.seen, key)
	body, ok := f.pages[key]
	if !ok {
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestDiscoverMailServersProviderPreset(t *testing.T) {
	resolver := &fakeDiscoveryResolver{}
	res, err := discoverForTest(t, resolver, nil, "someone@gmail.com")
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != "provider" || res.IMAP == nil || res.SMTP == nil {
		t.Fatalf("unexpected response: %+v", res)
	}
	if res.IMAP.Host != "imap.gmail.com" || res.IMAP.Port != 993 || res.IMAP.TLSMode != "tls" {
		t.Fatalf("imap = %+v", res.IMAP)
	}
	if res.SMTP.Host != "smtp.gmail.com" || res.SMTP.Port != 465 || res.SMTP.TLSMode != "tls" {
		t.Fatalf("smtp = %+v", res.SMTP)
	}
	if len(resolver.looked) != 0 {
		t.Fatalf("provider preset should not query DNS: %v", resolver.looked)
	}
}

func TestDiscoverMailServersMXProvider(t *testing.T) {
	resolver := &fakeDiscoveryResolver{
		mx: map[string][]*net.MX{
			"initexample.com": {
				{Host: "mx02.purelymail.com.", Pref: 20},
				{Host: "mx01.purelymail.com.", Pref: 10},
			},
		},
	}
	res, _ := discoverForTest(t, resolver, nil, "me@initexample.com")
	if res.Source != "mx" || res.IMAP == nil || res.SMTP == nil {
		t.Fatalf("unexpected response: %+v", res)
	}
	if res.IMAP.Host != "imap.purelymail.com" || res.SMTP.Host != "smtp.purelymail.com" {
		t.Fatalf("servers = %+v %+v", res.IMAP, res.SMTP)
	}
}

func TestDiscoverMailServersSRV(t *testing.T) {
	resolver := &fakeDiscoveryResolver{
		srv: map[string][]*net.SRV{
			"_imaps._tcp.custom.example":      {{Target: "imap01.custom.example.", Port: 993}},
			"_submission._tcp.custom.example": {{Target: "smtp01.custom.example.", Port: 587}},
		},
	}
	res, _ := discoverForTest(t, resolver, nil, "me@custom.example")
	if res.Source != "srv" || res.IMAP == nil || res.SMTP == nil {
		t.Fatalf("unexpected response: %+v", res)
	}
	if res.IMAP.Host != "imap01.custom.example" || res.IMAP.TLSMode != "tls" || res.IMAP.Port != 993 {
		t.Fatalf("imap = %+v", res.IMAP)
	}
	if res.SMTP.Host != "smtp01.custom.example" || res.SMTP.TLSMode != "starttls" || res.SMTP.Port != 587 {
		t.Fatalf("smtp = %+v", res.SMTP)
	}
}

func TestDiscoverMailServersAutoConfig(t *testing.T) {
	email := "me@example.org"
	const doc = `<?xml version="1.0"?>
<clientConfig version="1.1">
  <emailProvider id="example.org">
    <incomingServer type="imap">
      <hostname>imap.example.org</hostname>
      <port>993</port>
      <socketType>SSL</socketType>
      <username>%EMAILADDRESS%</username>
    </incomingServer>
    <outgoingServer type="smtp">
      <hostname>smtp.example.org</hostname>
      <port>587</port>
      <socketType>STARTTLS</socketType>
      <username>%EMAILLOCALPART%</username>
    </outgoingServer>
  </emailProvider>
</clientConfig>`
	client := &fakeDiscoveryHTTP{pages: map[string]string{
		"https://autoconfig.example.org/mail/config-v1.1.xml?emailaddress=me%40example.org": doc,
	}}
	res, _ := discoverForTest(t, &fakeDiscoveryResolver{}, client, email)
	if res.Source != "autoconfig" || res.IMAP == nil || res.SMTP == nil {
		t.Fatalf("unexpected response: %+v", res)
	}
	if res.IMAP.Host != "imap.example.org" || res.IMAP.TLSMode != "tls" || res.IMAP.Username != email {
		t.Fatalf("imap = %+v", res.IMAP)
	}
	if res.SMTP.Host != "smtp.example.org" || res.SMTP.TLSMode != "starttls" || res.SMTP.Username != "me" {
		t.Fatalf("smtp = %+v", res.SMTP)
	}
}

func TestDiscoverMailServersHostGuess(t *testing.T) {
	resolver := &fakeDiscoveryResolver{hosts: map[string][]string{
		"imap.guess.example": {"192.0.2.10"},
		"smtp.guess.example": {"192.0.2.11"},
	}}
	res, _ := discoverForTest(t, resolver, nil, "me@guess.example")
	if res.Source != "guess" || res.IMAP == nil || res.SMTP == nil {
		t.Fatalf("unexpected response: %+v", res)
	}
	if res.IMAP.Host != "imap.guess.example" || res.SMTP.Host != "smtp.guess.example" {
		t.Fatalf("servers = %+v %+v", res.IMAP, res.SMTP)
	}
}

func TestDiscoverMailServersNone(t *testing.T) {
	res, _ := discoverForTest(t, &fakeDiscoveryResolver{}, nil, "me@nowhere.example")
	if res.Source != "none" || res.IMAP != nil || res.SMTP != nil {
		t.Fatalf("unexpected response: %+v", res)
	}
}

func TestDiscoverMailServersRejectsInvalidEmail(t *testing.T) {
	res := discoverMailServers(context.Background(), &fakeDiscoveryResolver{}, nil, "not-an-email")
	if res.Source != "none" || res.IMAP != nil || res.SMTP != nil {
		t.Fatalf("unexpected response: %+v", res)
	}
}

func discoverForTest(t *testing.T, resolver discoveryResolver, client discoveryHTTPClient, email string) (mailboxDiscoverResponse, error) {
	t.Helper()
	return discoverMailServers(context.Background(), resolver, client, email), nil
}

func TestMailboxDiscoverEndpoint(t *testing.T) {
	env := newMailTestEnv(t)

	status, _, _ := env.do(http.MethodPost, "/api/mailboxes/discover", map[string]any{"email": "owner@gmail.com"}, false, false)
	mailTestWantStatus(t, "unauthenticated discover", status, http.StatusUnauthorized, nil)

	status, _, body := env.do(http.MethodPost, "/api/mailboxes/discover", map[string]any{"email": "bad"}, true, true)
	mailTestWantStatus(t, "invalid email discover", status, http.StatusUnprocessableEntity, body)

	status, _, body = env.do(http.MethodPost, "/api/mailboxes/discover", map[string]any{"email": "owner@gmail.com"}, true, true)
	mailTestWantStatus(t, "gmail discover", status, http.StatusOK, body)
	doc := mailTestJSON(t, "gmail discover", body)
	if doc["source"] != "provider" {
		t.Fatalf("source = %v", doc["source"])
	}
	imap := mailTestObj(t, "imap", doc["imap"])
	smtp := mailTestObj(t, "smtp", doc["smtp"])
	if imap["host"] != "imap.gmail.com" || smtp["host"] != "smtp.gmail.com" {
		t.Fatalf("unexpected servers: imap=%v smtp=%v", imap, smtp)
	}
}
