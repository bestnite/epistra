package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/descope/virtualwebauthn"
	"github.com/pquerna/otp/totp"
)

func (e *mailTestEnv) doWithSession(method, target string, body any, cookieToken, csrf string) (int, http.Header, []byte) {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(e.ctx, method, e.srv.URL+target, reader)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookieToken != "" {
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookieToken})
	}
	if csrf != "" {
		req.Header.Set(CSRFTokenHeader, csrf)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, target, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, resp.Header, data
}

func responseSessionCookie(t *testing.T, header http.Header) string {
	t.Helper()
	resp := &http.Response{Header: header}
	for _, cookie := range resp.Cookies() {
		if cookie.Name == SessionCookieName && cookie.Value != "" {
			return cookie.Value
		}
	}
	t.Fatalf("response did not set %s: %v", SessionCookieName, header.Values("Set-Cookie"))
	return ""
}

func apiWrongTOTPCode(t *testing.T, secret string, now time.Time) string {
	t.Helper()
	for _, candidate := range []string{"000000", "111111", "999999"} {
		conflict := false
		for _, offset := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
			code, err := totp.GenerateCode(secret, now.Add(offset))
			if err != nil {
				t.Fatalf("GenerateCode: %v", err)
			}
			if code == candidate {
				conflict = true
				break
			}
		}
		if !conflict {
			return candidate
		}
	}
	t.Fatal("could not pick a wrong TOTP code")
	return ""
}

func TestSessionAuthMethodsAlwaysPresent(t *testing.T) {
	// Uninitialized runtime still returns the block with zero values.
	handler := NewServer(nil).Handler()
	req := httptest.NewRequest(http.MethodGet, "/api/session", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("uninitialized session status = %d body=%s", rec.Code, rec.Body.String())
	}
	doc := apiTestDecode(t, rec.Body.Bytes())
	methods, ok := doc["authMethods"].(map[string]any)
	if !ok {
		t.Fatalf("uninitialized session missing authMethods: %s", rec.Body.String())
	}
	if methods["totpEnabled"] != false || methods["passkeyCount"] != float64(0) {
		t.Fatalf("uninitialized authMethods = %#v", methods)
	}

	env := newMailTestEnv(t)
	status, _, body := env.do(http.MethodGet, "/api/session", nil, false, false)
	intExpect(t, "initialized session", status, http.StatusOK, body)
	doc = intJSON(t, "initialized session", body)
	methods = intMap(t, "initialized session", doc, "authMethods")
	if intBool(t, "authMethods", methods, "totpEnabled") || intNumber(t, "authMethods", methods, "passkeyCount") != 0 {
		t.Fatalf("initial authMethods = %#v", methods)
	}
}

func TestTOTPAPIFlow(t *testing.T) {
	env := newMailTestEnv(t)

	// A freshly logged-in session has no fresh-auth window yet.
	status, header, body := env.do(http.MethodPost, "/api/auth/login", map[string]any{"password": env.password}, false, false)
	intExpect(t, "new password login", status, http.StatusOK, body)
	newToken := responseSessionCookie(t, header)
	newCSRF := intString(t, "new password login", intJSON(t, "new password login", body), "csrfToken")

	status, _, body = env.doWithSession(http.MethodPost, "/api/auth/totp/setup", map[string]any{}, newToken, newCSRF)
	intExpect(t, "totp setup without fresh auth", status, http.StatusForbidden, body)
	if title, _, _ := intErrorTitles(t, "totp setup without fresh auth", body); title != "reauth_required" {
		t.Fatalf("totp setup without fresh auth title = %q", title)
	}

	// Mutating management endpoints require CSRF.
	status, _, body = env.do(http.MethodPost, "/api/auth/totp/setup", map[string]any{}, true, false)
	intExpect(t, "totp setup without csrf", status, http.StatusForbidden, body)
	if title, _, _ := intErrorTitles(t, "totp setup without csrf", body); title != "csrf_invalid" {
		t.Fatalf("totp setup without csrf title = %q", title)
	}

	status, _, body = env.do(http.MethodPost, "/api/auth/totp/setup", map[string]any{}, true, true)
	intExpect(t, "totp setup", status, http.StatusOK, body)
	setupDoc := intJSON(t, "totp setup", body)
	secret := intString(t, "totp setup", setupDoc, "secret")
	uri := intString(t, "totp setup", setupDoc, "otpauthUri")
	if !strings.HasPrefix(uri, "otpauth://totp/Mail:owner?") || !strings.Contains(uri, "secret="+secret) {
		t.Fatalf("otpauthUri = %q", uri)
	}

	now := time.Now().UTC()
	badCode := apiWrongTOTPCode(t, secret, now)
	status, _, body = env.do(http.MethodPost, "/api/auth/totp/enable", map[string]any{"secret": secret, "code": badCode}, true, true)
	intExpect(t, "totp enable wrong code", status, http.StatusUnprocessableEntity, body)
	if title, _, _ := intErrorTitles(t, "totp enable wrong code", body); title != "totp_invalid" {
		t.Fatalf("totp enable wrong code title = %q", title)
	}

	code, err := totp.GenerateCode(secret, now)
	if err != nil {
		t.Fatalf("GenerateCode: %v", err)
	}
	status, _, body = env.do(http.MethodPost, "/api/auth/totp/enable", map[string]any{"secret": secret, "code": code}, true, true)
	intExpect(t, "totp enable", status, http.StatusOK, body)
	if !intBool(t, "totp enable", intJSON(t, "totp enable", body), "ok") {
		t.Fatalf("totp enable body = %s", body)
	}

	status, _, body = env.do(http.MethodGet, "/api/session", nil, false, false)
	intExpect(t, "session after enable", status, http.StatusOK, body)
	methods := intMap(t, "session after enable", intJSON(t, "session after enable", body), "authMethods")
	if !intBool(t, "session after enable", methods, "totpEnabled") {
		t.Fatalf("authMethods after enable = %#v", methods)
	}
	status, _, body = env.do(http.MethodGet, "/api/auth/mfa", nil, true, false)
	intExpect(t, "mfa status", status, http.StatusOK, body)
	mfaDoc := intJSON(t, "mfa status", body)
	if !intBool(t, "mfa status", mfaDoc, "totpEnabled") {
		t.Fatalf("mfa status = %#v", mfaDoc)
	}
	if list := intSlice(t, "mfa status", mfaDoc, "passkeys"); len(list) != 0 {
		t.Fatalf("mfa passkeys = %#v, want empty", list)
	}

	// Wrong password keeps the generic unauthorized error and detail.
	status, _, body = env.do(http.MethodPost, "/api/auth/login", map[string]any{"password": "wrong-password"}, false, false)
	intExpect(t, "login wrong password", status, http.StatusUnauthorized, body)
	title, detail, _ := intErrorTitles(t, "login wrong password", body)
	if title != "unauthorized" || detail != "invalid credentials" {
		t.Fatalf("login wrong password = title %q detail %q", title, detail)
	}
	// Correct password without a code demands TOTP.
	status, _, body = env.do(http.MethodPost, "/api/auth/login", map[string]any{"password": env.password}, false, false)
	intExpect(t, "login totp required", status, http.StatusUnauthorized, body)
	title, detail, _ = intErrorTitles(t, "login totp required", body)
	if title != "totp_required" || detail != "two-factor code required" {
		t.Fatalf("login totp required = title %q detail %q", title, detail)
	}
	// Invalid code.
	badCode = apiWrongTOTPCode(t, secret, time.Now().UTC())
	status, _, body = env.do(http.MethodPost, "/api/auth/login", map[string]any{"password": env.password, "totpCode": badCode}, false, false)
	intExpect(t, "login totp invalid", status, http.StatusUnauthorized, body)
	title, detail, _ = intErrorTitles(t, "login totp invalid", body)
	if title != "totp_invalid" || detail != "invalid two-factor code" {
		t.Fatalf("login totp invalid = title %q detail %q", title, detail)
	}
	// Valid code logs in with the normal login response and cookie.
	code, err = totp.GenerateCode(secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("GenerateCode login: %v", err)
	}
	status, header, body = env.do(http.MethodPost, "/api/auth/login", map[string]any{"password": env.password, "totpCode": code}, false, false)
	intExpect(t, "login totp valid", status, http.StatusOK, body)
	responseSessionCookie(t, header)
	loginDoc := intJSON(t, "login totp valid", body)
	if !intBool(t, "login totp valid", loginDoc, "authenticated") || intString(t, "login totp valid", loginDoc, "csrfToken") == "" {
		t.Fatalf("login totp valid body = %s", body)
	}
	// The same time step cannot be replayed.
	status, _, body = env.do(http.MethodPost, "/api/auth/login", map[string]any{"password": env.password, "totpCode": code}, false, false)
	intExpect(t, "login totp replay", status, http.StatusUnauthorized, body)
	if title, _, _ := intErrorTitles(t, "login totp replay", body); title != "totp_invalid" {
		t.Fatalf("login totp replay title = %q", title)
	}

	// Disable clears TOTP and restores password-only login.
	status, _, body = env.do(http.MethodPost, "/api/auth/totp/disable", map[string]any{}, true, true)
	intExpect(t, "totp disable", status, http.StatusOK, body)
	if !intBool(t, "totp disable", intJSON(t, "totp disable", body), "ok") {
		t.Fatalf("totp disable body = %s", body)
	}
	status, _, body = env.do(http.MethodGet, "/api/auth/mfa", nil, true, false)
	intExpect(t, "mfa status disabled", status, http.StatusOK, body)
	if intBool(t, "mfa status disabled", intJSON(t, "mfa status disabled", body), "totpEnabled") {
		t.Fatalf("mfa still enabled: %s", body)
	}
	status, _, body = env.do(http.MethodPost, "/api/auth/login", map[string]any{"password": env.password}, false, false)
	intExpect(t, "login after disable", status, http.StatusOK, body)
}

func TestPasskeyAPIFlow(t *testing.T) {
	env := newMailTestEnv(t)
	rp := virtualwebauthn.RelyingParty{Name: "Mail", ID: "mail.example.test", Origin: "https://mail.example.test"}
	authenticator := virtualwebauthn.NewAuthenticator()
	cred := virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)

	// Registration requires a fresh session.
	status, header, body := env.do(http.MethodPost, "/api/auth/login", map[string]any{"password": env.password}, false, false)
	intExpect(t, "passkey test new login", status, http.StatusOK, body)
	newToken := responseSessionCookie(t, header)
	newCSRF := intString(t, "passkey test new login", intJSON(t, "passkey test new login", body), "csrfToken")
	status, _, body = env.doWithSession(http.MethodPost, "/api/auth/passkey/register/begin", map[string]any{"name": "Laptop"}, newToken, newCSRF)
	intExpect(t, "passkey register without fresh auth", status, http.StatusForbidden, body)
	if title, _, _ := intErrorTitles(t, "passkey register without fresh auth", body); title != "reauth_required" {
		t.Fatalf("passkey register without fresh auth title = %q", title)
	}

	// Begin and finish registration.
	status, _, body = env.do(http.MethodPost, "/api/auth/passkey/register/begin", map[string]any{"name": "Laptop"}, true, true)
	intExpect(t, "passkey register begin", status, http.StatusOK, body)
	var beginDoc struct {
		ChallengeID string          `json:"challengeId"`
		Options     json.RawMessage `json:"options"`
	}
	if err := json.Unmarshal(body, &beginDoc); err != nil {
		t.Fatalf("decode register begin: %v body=%s", err, body)
	}
	if beginDoc.ChallengeID == "" || len(beginDoc.Options) == 0 {
		t.Fatalf("register begin body = %s", body)
	}
	var optionMap map[string]any
	if err := json.Unmarshal(beginDoc.Options, &optionMap); err != nil {
		t.Fatalf("decode register options: %v", err)
	}
	if _, wrapped := optionMap["publicKey"]; wrapped {
		t.Fatalf("register options must be PublicKeyCredentialCreationOptions, got %s", beginDoc.Options)
	}
	if _, ok := optionMap["rp"]; !ok {
		t.Fatalf("register options missing rp: %s", beginDoc.Options)
	}
	parsedAttestation, err := virtualwebauthn.ParseAttestationOptions(string(beginDoc.Options))
	if err != nil {
		t.Fatalf("ParseAttestationOptions: %v", err)
	}
	attestationResponse := virtualwebauthn.CreateAttestationResponse(rp, authenticator, cred, *parsedAttestation)
	status, _, body = env.do(http.MethodPost, "/api/auth/passkey/register/finish", map[string]any{
		"challengeId": beginDoc.ChallengeID,
		"credential":  json.RawMessage(attestationResponse),
	}, true, true)
	intExpect(t, "passkey register finish", status, http.StatusOK, body)
	finishDoc := intJSON(t, "passkey register finish", body)
	if !intBool(t, "passkey register finish", finishDoc, "ok") {
		t.Fatalf("register finish body = %s", body)
	}
	passkey := intMap(t, "passkey register finish", finishDoc, "passkey")
	passkeyID := intString(t, "passkey register finish", passkey, "id")
	if passkeyID == "" || intString(t, "passkey register finish", passkey, "name") != "Laptop" || intString(t, "passkey register finish", passkey, "createdAt") == "" {
		t.Fatalf("registered passkey = %#v", passkey)
	}

	status, _, body = env.do(http.MethodGet, "/api/auth/mfa", nil, true, false)
	intExpect(t, "mfa status with passkey", status, http.StatusOK, body)
	mfaDoc := intJSON(t, "mfa status with passkey", body)
	list := intSlice(t, "mfa status with passkey", mfaDoc, "passkeys")
	if len(list) != 1 {
		t.Fatalf("mfa passkeys = %#v", list)
	}
	status, _, body = env.do(http.MethodGet, "/api/session", nil, false, false)
	intExpect(t, "session with passkey", status, http.StatusOK, body)
	methods := intMap(t, "session with passkey", intJSON(t, "session with passkey", body), "authMethods")
	if intNumber(t, "session with passkey", methods, "passkeyCount") != 1 {
		t.Fatalf("authMethods passkeyCount = %#v", methods)
	}

	// Enable TOTP to prove passkey login is not blocked by it.
	status, _, body = env.do(http.MethodPost, "/api/auth/totp/setup", map[string]any{}, true, true)
	intExpect(t, "passkey test totp setup", status, http.StatusOK, body)
	secret := intString(t, "passkey test totp setup", intJSON(t, "passkey test totp setup", body), "secret")
	code, err := totp.GenerateCode(secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("GenerateCode: %v", err)
	}
	status, _, body = env.do(http.MethodPost, "/api/auth/totp/enable", map[string]any{"secret": secret, "code": code}, true, true)
	intExpect(t, "passkey test totp enable", status, http.StatusOK, body)

	// Public passkey login without any session cookie or CSRF token.
	status, _, body = env.do(http.MethodPost, "/api/auth/passkey/login/begin", map[string]any{}, false, false)
	intExpect(t, "passkey login begin", status, http.StatusOK, body)
	var loginBegin struct {
		ChallengeID string          `json:"challengeId"`
		Options     json.RawMessage `json:"options"`
	}
	if err := json.Unmarshal(body, &loginBegin); err != nil {
		t.Fatalf("decode login begin: %v body=%s", err, body)
	}
	if loginBegin.ChallengeID == "" || len(loginBegin.Options) == 0 {
		t.Fatalf("login begin body = %s", body)
	}
	optionMap = map[string]any{}
	if err := json.Unmarshal(loginBegin.Options, &optionMap); err != nil {
		t.Fatalf("decode login options: %v", err)
	}
	if _, wrapped := optionMap["publicKey"]; wrapped {
		t.Fatalf("login options must be PublicKeyCredentialRequestOptions, got %s", loginBegin.Options)
	}
	parsedAssertion, err := virtualwebauthn.ParseAssertionOptions(string(loginBegin.Options))
	if err != nil {
		t.Fatalf("ParseAssertionOptions: %v", err)
	}
	authenticator.Options.UserHandle = []byte("owner")
	authenticator.AddCredential(cred)
	assertionResponse := virtualwebauthn.CreateAssertionResponse(rp, authenticator, cred, *parsedAssertion)
	status, header, body = env.do(http.MethodPost, "/api/auth/passkey/login/finish", map[string]any{
		"challengeId": loginBegin.ChallengeID,
		"credential":  json.RawMessage(assertionResponse),
	}, false, false)
	intExpect(t, "passkey login finish", status, http.StatusOK, body)
	passkeyToken := responseSessionCookie(t, header)
	loginDoc := intJSON(t, "passkey login finish", body)
	if !intBool(t, "passkey login finish", loginDoc, "authenticated") {
		t.Fatalf("passkey login body = %s", body)
	}
	if intString(t, "passkey login finish", loginDoc, "csrfToken") == "" ||
		intString(t, "passkey login finish", loginDoc, "sessionId") == "" {
		t.Fatalf("passkey login response fields = %s", body)
	}
	if user := intMap(t, "passkey login finish", loginDoc, "user"); intString(t, "passkey login finish", user, "name") != "owner" {
		t.Fatalf("passkey login user = %#v", user)
	}
	status, _, body = env.doWithSession(http.MethodGet, "/api/session", nil, passkeyToken, "")
	intExpect(t, "session with passkey cookie", status, http.StatusOK, body)
	if !intBool(t, "session with passkey cookie", intJSON(t, "session with passkey cookie", body), "authenticated") {
		t.Fatalf("passkey session not authenticated: %s", body)
	}

	// Replaying a consumed challenge fails.
	status, _, body = env.do(http.MethodPost, "/api/auth/passkey/login/finish", map[string]any{
		"challengeId": loginBegin.ChallengeID,
		"credential":  json.RawMessage(assertionResponse),
	}, false, false)
	intExpect(t, "passkey login replay", status, http.StatusUnauthorized, body)
	if title, _, _ := intErrorTitles(t, "passkey login replay", body); title != "passkey_failed" {
		t.Fatalf("passkey login replay title = %q", title)
	}
	// An unknown challenge also fails with passkey_failed.
	status, _, body = env.do(http.MethodPost, "/api/auth/passkey/login/finish", map[string]any{
		"challengeId": "does-not-exist",
		"credential":  map[string]any{},
	}, false, false)
	intExpect(t, "passkey login unknown challenge", status, http.StatusUnauthorized, body)
	if title, _, _ := intErrorTitles(t, "passkey login unknown challenge", body); title != "passkey_failed" {
		t.Fatalf("passkey login unknown challenge title = %q", title)
	}

	// Delete requires CSRF and fresh auth; unknown ids return 404.
	status, _, body = env.do(http.MethodDelete, "/api/auth/passkeys/"+passkeyID, nil, true, false)
	intExpect(t, "passkey delete without csrf", status, http.StatusForbidden, body)
	status, _, body = env.do(http.MethodDelete, "/api/auth/passkeys/pk_unknown", nil, true, true)
	intExpect(t, "passkey delete unknown", status, http.StatusNotFound, body)
	status, _, body = env.do(http.MethodDelete, "/api/auth/passkeys/"+passkeyID, nil, true, true)
	intExpect(t, "passkey delete", status, http.StatusOK, body)
	if !intBool(t, "passkey delete", intJSON(t, "passkey delete", body), "ok") {
		t.Fatalf("passkey delete body = %s", body)
	}

	// No passkeys remain: login begin reports passkey_unavailable.
	status, _, body = env.do(http.MethodPost, "/api/auth/passkey/login/begin", map[string]any{}, false, false)
	intExpect(t, "passkey login begin without passkeys", status, http.StatusConflict, body)
	if title, _, _ := intErrorTitles(t, "passkey login begin without passkeys", body); title != "passkey_unavailable" {
		t.Fatalf("passkey login begin without passkeys title = %q", title)
	}
}
