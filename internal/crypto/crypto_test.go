package crypto

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"sync"
	"testing"
)

func testKey(seed byte) []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = seed + byte(i)
	}
	return key
}

func TestNewCipherRejectsWrongKeySizes(t *testing.T) {
	for _, n := range []int{0, 1, 16, 24, 31, 33, 64} {
		key := make([]byte, n)
		if c, err := NewCipher(key); err == nil || c != nil {
			t.Fatalf("NewCipher(%d bytes) = (%v, %v), want error", n, c, err)
		}
	}
	for _, key := range [][]byte{testKey(0), testKey(77), bytes.Repeat([]byte{0xff}, 32)} {
		c, err := NewCipher(key)
		if err != nil || c == nil {
			t.Fatalf("NewCipher(valid) = (%v, %v), want cipher", c, err)
		}
	}
}

func TestGenerateMasterKey(t *testing.T) {
	a, err := GenerateMasterKey()
	if err != nil {
		t.Fatalf("GenerateMasterKey: %v", err)
	}
	b, err := GenerateMasterKey()
	if err != nil {
		t.Fatalf("GenerateMasterKey second call: %v", err)
	}
	if len(a) != 32 || len(b) != 32 {
		t.Fatalf("key lengths = %d, %d; want 32", len(a), len(b))
	}
	if bytes.Equal(a, b) {
		t.Fatal("two generated master keys are identical")
	}
	if bytes.Equal(a, make([]byte, 32)) || bytes.Equal(b, make([]byte, 32)) {
		t.Fatal("generated master key is all zero")
	}
	if _, err := NewCipher(a); err != nil {
		t.Fatalf("generated key rejected by NewCipher: %v", err)
	}
}

func TestMasterKeyEncodingRoundTrip(t *testing.T) {
	keys := [][]byte{
		make([]byte, 32),
		bytes.Repeat([]byte{0xff}, 32),
		testKey(0),
		{0xfb, 0xff, 0xfe, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d,
			0x0e, 0x0f, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d},
	}
	for _, key := range keys {
		encoded, err := EncodeMasterKey(key)
		if err != nil {
			t.Fatalf("EncodeMasterKey: %v", err)
		}
		if strings.ContainsAny(encoded, "=+/\n\r ") {
			t.Fatalf("encoded key %q is not unpadded base64url", encoded)
		}
		if encoded != base64.RawURLEncoding.EncodeToString(key) {
			t.Fatalf("encoded key = %q, want raw base64url", encoded)
		}
		decoded, err := DecodeMasterKey(encoded)
		if err != nil {
			t.Fatalf("DecodeMasterKey(%q): %v", encoded, err)
		}
		if !bytes.Equal(decoded, key) {
			t.Fatalf("decoded key mismatch")
		}
		decoded[0] ^= 0xff
		if bytes.Equal(decoded, key) {
			t.Fatal("decoded key aliases input")
		}
	}
}

func TestMasterKeyEncodingRejectsInvalid(t *testing.T) {
	for _, n := range []int{0, 1, 16, 31, 33, 48} {
		if got, err := EncodeMasterKey(make([]byte, n)); err == nil || got != "" {
			t.Fatalf("EncodeMasterKey(%d bytes) = (%q, %v), want error", n, got, err)
		}
	}
	valid := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	padded := base64.URLEncoding.EncodeToString(make([]byte, 32))
	for _, input := range []string{
		"",
		"!not-base64!",
		" " + valid,
		valid + " ",
		valid + "\n",
		valid + "=",
		padded,
		base64.RawURLEncoding.EncodeToString(make([]byte, 31)),
		base64.RawURLEncoding.EncodeToString(make([]byte, 33)),
		base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
		strings.Repeat("A", 50),
		valid[:len(valid)-1],
	} {
		if key, err := DecodeMasterKey(input); err == nil || key != nil {
			t.Fatalf("DecodeMasterKey(%q) = (%x, %v), want error", input, key, err)
		}
	}
	// Standard base64 alphabet characters are not accepted when they differ
	// from the URL-safe alphabet.
	raw := bytes.Repeat([]byte{0xfb}, 32)
	std := base64.RawStdEncoding.EncodeToString(raw)
	if strings.ContainsAny(std, "+/") {
		if _, err := DecodeMasterKey(std); err == nil {
			t.Fatalf("DecodeMasterKey accepted standard base64 %q", std)
		}
	}
}

func TestCipherSealOpenRoundTrip(t *testing.T) {
	key := testKey(3)
	c, err := NewCipher(key)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	allBytes := make([]byte, 256)
	for i := range allBytes {
		allBytes[i] = byte(i)
	}
	tests := []struct {
		name      string
		plaintext []byte
		aad       string
	}{
		{"empty", []byte{}, ""},
		{"nil plaintext", nil, "mailbox:credential:mb_1"},
		{"short", []byte("secret"), "destination:secret:dst_1"},
		{"binary", allBytes, "oauth:state"},
		{"utf8 aad", []byte("pässwörd-秘密"), "context/with/ünicode"},
		{"long", bytes.Repeat([]byte("0123456789abcdef"), 512), "aad-long"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			token, err := c.Seal(tt.plaintext, tt.aad)
			if err != nil {
				t.Fatalf("Seal: %v", err)
			}
			if !strings.HasPrefix(token, "v1:") {
				t.Fatalf("token %q does not have v1 prefix", token)
			}
			if strings.ContainsAny(token[len("v1:"):], "=+/ \n\r") {
				t.Fatalf("token payload is not unpadded base64url: %q", token)
			}
			payload, err := base64.RawURLEncoding.DecodeString(token[len("v1:"):])
			if err != nil {
				t.Fatalf("token payload is not raw base64url: %v", err)
			}
			// 12-byte nonce plus ciphertext plus 16-byte GCM tag.
			if want := 12 + len(tt.plaintext) + 16; len(payload) != want {
				t.Fatalf("payload length = %d, want %d", len(payload), want)
			}
			got, err := c.Open(token, tt.aad)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if !bytes.Equal(got, tt.plaintext) {
				t.Fatalf("Open plaintext = %x, want %x", got, tt.plaintext)
			}
			// Opening is repeatable and does not mutate the token.
			again, err := c.Open(token, tt.aad)
			if err != nil || !bytes.Equal(again, tt.plaintext) {
				t.Fatalf("second Open = (%x, %v)", again, err)
			}
		})
	}
}

func TestCipherUsesFreshNonce(t *testing.T) {
	c, err := NewCipher(testKey(9))
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	seen := make(map[string]bool)
	for i := 0; i < 64; i++ {
		token, err := c.Seal([]byte("same plaintext"), "same-aad")
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if seen[token] {
			t.Fatalf("duplicate token generated on iteration %d", i)
		}
		seen[token] = true
	}
}

func TestCipherOpenRejectsTamperingAndWrongContext(t *testing.T) {
	c, err := NewCipher(testKey(5))
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	other, err := NewCipher(testKey(99))
	if err != nil {
		t.Fatalf("NewCipher(other): %v", err)
	}
	plaintext := []byte("top secret credential")
	aad := "mailbox:credential:mb_abc"
	token, err := c.Seal(plaintext, aad)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, "v1:"))
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	encodedPayload := strings.TrimPrefix(token, "v1:")
	mutate := func(fn func([]byte) []byte) string {
		cp := append([]byte(nil), payload...)
		cp = fn(cp)
		return "v1:" + base64.RawURLEncoding.EncodeToString(cp)
	}

	badTokens := []struct {
		name  string
		token string
		aad   string
	}{
		{"wrong aad", token, "mailbox:credential:mb_other"},
		{"empty aad", token, ""},
		{"extra aad suffix", token, aad + "x"},
		{"empty token", "", aad},
		{"missing version", strings.TrimPrefix(token, "v1:"), aad},
		{"unknown version", "v2:" + strings.TrimPrefix(token, "v1:"), aad},
		{"empty payload", "v1:", aad},
		{"bad base64", "v1:!!!!", aad},
		{"padded payload", token + "=", aad},
		{"newline inside payload", "v1:" + encodedPayload[:8] + "\n" + encodedPayload[8:], aad},
		{"carriage return inside payload", "v1:" + encodedPayload[:8] + "\r" + encodedPayload[8:], aad},
		{"truncated payload", token[:len(token)-1], aad},
		{"truncated ciphertext", mutate(func(b []byte) []byte { return b[:len(b)-17] }), aad},
		{"nonce only", mutate(func(b []byte) []byte { return b[:12] }), aad},
		{"flip nonce bit", mutate(func(b []byte) []byte { b[0] ^= 0x01; return b }), aad},
		{"flip ciphertext bit", mutate(func(b []byte) []byte { b[13] ^= 0x80; return b }), aad},
		{"flip tag bit", mutate(func(b []byte) []byte { b[len(b)-1] ^= 0x01; return b }), aad},
		{"append ciphertext byte", mutate(func(b []byte) []byte { return append(b, 0) }), aad},
	}
	for _, tt := range badTokens {
		t.Run(tt.name, func(t *testing.T) {
			got, err := c.Open(tt.token, tt.aad)
			if err == nil || got != nil {
				t.Fatalf("Open = (%x, %v), want rejection", got, err)
			}
		})
	}
	if _, err := other.Open(token, aad); err == nil {
		t.Fatal("Open with wrong key unexpectedly succeeded")
	}

	var nilCipher *Cipher
	if _, err := nilCipher.Seal(plaintext, aad); err == nil {
		t.Fatal("nil Cipher.Seal succeeded")
	}
	if _, err := nilCipher.Open(token, aad); err == nil {
		t.Fatal("nil Cipher.Open succeeded")
	}
	var zero Cipher
	if _, err := zero.Seal(plaintext, aad); err == nil {
		t.Fatal("zero Cipher.Seal succeeded")
	}
	if _, err := zero.Open(token, aad); err == nil {
		t.Fatal("zero Cipher.Open succeeded")
	}
}

func TestCipherDifferentAADCannotDecrypt(t *testing.T) {
	c, err := NewCipher(testKey(11))
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	token, err := c.Seal([]byte("value"), "context-a")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if _, err := c.Open(token, "context-b"); err == nil {
		t.Fatal("token opened under a different AAD")
	}
}

func TestCipherConcurrentUse(t *testing.T) {
	c, err := NewCipher(testKey(21))
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	tokens := make(chan string, workers*20)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			aad := "ctx-" + string(rune('a'+id))
			for i := 0; i < 20; i++ {
				plain := []byte{byte(id), byte(i), 'x'}
				tok, err := c.Seal(plain, aad)
				if err != nil {
					errs <- err
					return
				}
				tokens <- tok
				got, err := c.Open(tok, aad)
				if err != nil || !bytes.Equal(got, plain) {
					errs <- err
					return
				}
				if _, err := c.Open(tok, "wrong"); err == nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent cipher operation failed: %v", err)
	}
	close(tokens)
	seen := make(map[string]bool)
	for tok := range tokens {
		if seen[tok] {
			t.Fatalf("duplicate token under concurrency: %q", tok)
		}
		seen[tok] = true
	}
}

func TestHashPasswordAndVerify(t *testing.T) {
	const password = "correct horse battery staple — 密码"
	encoded, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 {
		t.Fatalf("encoded hash has %d parts, want 6: %q", len(parts), encoded)
	}
	if parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v=19" {
		t.Fatalf("unexpected hash header: %q", encoded)
	}
	if parts[3] != "m=65536,t=3,p=2" {
		t.Fatalf("unexpected hash params: %q", parts[3])
	}
	if strings.ContainsAny(parts[4], "= \n\r") || strings.ContainsAny(parts[5], "= \n\r") {
		t.Fatalf("salt/hash must use unpadded standard base64: %q", encoded)
	}
	if salt, err := base64.RawStdEncoding.DecodeString(parts[4]); err != nil || len(salt) != 16 {
		t.Fatalf("salt decoding: len=%d err=%v", len(salt), err)
	}
	if key, err := base64.RawStdEncoding.DecodeString(parts[5]); err != nil || len(key) != 32 {
		t.Fatalf("key decoding: len=%d err=%v", len(key), err)
	}
	if !VerifyPassword(encoded, password) {
		t.Fatal("VerifyPassword rejected the correct password")
	}
	for _, wrong := range []string{
		"",
		"wrong",
		password + " ",
		" " + password,
		password + "\x00",
		strings.ToUpper(password),
	} {
		if VerifyPassword(encoded, wrong) {
			t.Fatalf("VerifyPassword accepted wrong password %q", wrong)
		}
	}

	second, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword second: %v", err)
	}
	if second == encoded {
		t.Fatal("two hashes of the same password are identical (missing salt)")
	}
	if !VerifyPassword(second, password) {
		t.Fatal("VerifyPassword rejected second hash")
	}
	if VerifyPassword(second, "not the password") {
		t.Fatal("VerifyPassword accepted wrong password for second hash")
	}

	emptyHash, err := HashPassword("")
	if err != nil {
		t.Fatalf("HashPassword(empty): %v", err)
	}
	if !VerifyPassword(emptyHash, "") || VerifyPassword(emptyHash, "x") {
		t.Fatal("empty password verification is incorrect")
	}
}

func TestVerifyPasswordRejectsMalformedEncodings(t *testing.T) {
	encoded, err := HashPassword("password-for-malformed-tests")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	parts := strings.Split(encoded, "$")
	withParam := func(params string) string {
		cp := append([]string(nil), parts...)
		cp[3] = params
		return strings.Join(cp, "$")
	}
	replacePart := func(index int, value string) string {
		cp := append([]string(nil), parts...)
		cp[index] = value
		return strings.Join(cp, "$")
	}
	flippedKey := []byte(parts[5])
	if flippedKey[0] == 'A' {
		flippedKey[0] = 'B'
	} else {
		flippedKey[0] = 'A'
	}
	otherSalt := base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{0x7f}, 16))

	cases := map[string]string{
		"empty":             "",
		"garbage":           "not-a-hash",
		"too few parts":     strings.Join(parts[:5], "$"),
		"too many parts":    encoded + "$extra",
		"wrong algorithm":   replacePart(1, "argon2i"),
		"wrong version":     replacePart(2, "v=18"),
		"missing version":   replacePart(2, "19"),
		"no version field":  strings.Join([]string{"", "argon2id", parts[3], parts[4], parts[5]}, "$"),
		"bad salt base64":   replacePart(4, "!!!!"),
		"padded salt":       replacePart(4, parts[4]+"="),
		"newline in salt":   replacePart(4, parts[4][:4]+"\n"+parts[4][4:]),
		"short salt":        replacePart(4, base64.RawStdEncoding.EncodeToString([]byte("short"))),
		"bad key base64":    replacePart(5, "!!!!"),
		"padded key":        replacePart(5, parts[5]+"="),
		"newline in key":    replacePart(5, parts[5][:4]+"\r\n"+parts[5][4:]),
		"short key":         replacePart(5, base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 8))),
		"long key":          replacePart(5, base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 65))),
		"flipped key":       replacePart(5, string(flippedKey)),
		"different salt":    replacePart(4, otherSalt),
		"zero iterations":   withParam("m=65536,t=0,p=2"),
		"negative memory":   withParam("m=-1,t=3,p=2"),
		"missing parameter": withParam("m=65536,t=3"),
		"extra parameter":   withParam("m=65536,t=3,p=2,x=1"),
		"duplicate param":   withParam("m=65536,t=3,p=2,p=2"),
		"garbage param":     withParam("m=65536,t=abc,p=2"),
		"huge memory":       withParam("m=999999999,t=3,p=2"),
		"huge iterations":   withParam("m=65536,t=999999,p=2"),
		"huge parallelism":  withParam("m=65536,t=3,p=200"),
		"too little memory": withParam("m=8,t=3,p=2"),
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			if VerifyPassword(bad, "password-for-malformed-tests") {
				t.Fatalf("VerifyPassword accepted malformed encoding %q", bad)
			}
		})
	}
	// Reordered but otherwise valid parameters still describe the same hash.
	reordered := withParam("p=2,m=65536,t=3")
	if !VerifyPassword(reordered, "password-for-malformed-tests") {
		t.Fatal("VerifyPassword rejected reordered valid parameters")
	}
}

func TestHashToken(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{"", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		{"abc", "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
		{"token-with-unicode-秘密", ""},
	}
	for _, tt := range tests {
		got := HashToken(tt.raw)
		if len(got) != 64 || strings.ToLower(got) != got {
			t.Fatalf("HashToken(%q) = %q, want 64 lowercase hex chars", tt.raw, got)
		}
		if _, err := hex.DecodeString(got); err != nil {
			t.Fatalf("HashToken(%q) = %q, not hex: %v", tt.raw, got, err)
		}
		if tt.want != "" && got != tt.want {
			t.Fatalf("HashToken(%q) = %q, want %q", tt.raw, got, tt.want)
		}
		if got != HashToken(tt.raw) {
			t.Fatalf("HashToken(%q) is not deterministic", tt.raw)
		}
	}
	if HashToken("a") == HashToken("b") || HashToken("token") == HashToken("token ") {
		t.Fatal("HashToken collided for distinct inputs")
	}
}

func TestConstantTimeEqual(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"", "", true},
		{"abc", "abc", true},
		{"abc", "abd", false},
		{"abc", "ab", false},
		{"abc", "abcd", false},
		{"秘密", "秘密", true},
		{"秘密", "秘蜜", false},
		{"\x00\xff", "\x00\xff", true},
		{"\x00\xff", "\x00\xfe", false},
	} {
		if got := ConstantTimeEqual(tt.a, tt.b); got != tt.want {
			t.Fatalf("ConstantTimeEqual(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}
