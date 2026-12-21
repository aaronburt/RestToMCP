package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

const encTestYAML = `
version: 1
tools:
  - name: %s
    description: test
    profiles:
      - default
    request:
      method: GET
      url: https://example.com/x
`

func testYAML(name string) []byte { return []byte(strings.Replace(encTestYAML, "%s", name, 1)) }

func mustKey(t *testing.T) []byte {
	t.Helper()
	s, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	k, err := parseKey(s)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestEncryptRoundTripAndTamper(t *testing.T) {
	k1, k2 := mustKey(t), mustKey(t)
	blob, err := Encrypt(k1, []byte("hello"), 7)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob, []byte("hello")) {
		t.Error("plaintext visible in the file")
	}
	pt, v, err := Decrypt([][]byte{k2, k1}, blob)
	if err != nil || string(pt) != "hello" || v != 7 {
		t.Fatalf("got %q %d %v", pt, v, err)
	}
	if _, _, err := Decrypt([][]byte{k2}, blob); err == nil {
		t.Error("opened with the wrong key")
	}
	for _, i := range []int{3, len(encMagic) + 7, encHeaderLength + 1, len(blob) - 1} {
		bad := append([]byte(nil), blob...)
		bad[i] ^= 1
		if _, _, err := Decrypt([][]byte{k1}, bad); err == nil {
			t.Errorf("tampered byte %d accepted", i)
		}
	}
	if _, _, err := Decrypt([][]byte{k1}, []byte("short")); err == nil {
		t.Error("garbage accepted")
	}
}

func TestParseKeyRejectsBad(t *testing.T) {
	for _, s := range []string{"", "abc", "AAAA"} {
		if _, err := parseKey(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestSpecDetection(t *testing.T) {
	for spec, want := range map[string]bool{"tools.yaml": false, "tools.enc": true, "https://x/y": true, "http://localhost/y": true, "./a/tools.yml": false} {
		if isEncryptedSpec(spec) != want {
			t.Errorf("%s: want %v", spec, want)
		}
	}
	env := func(k string) string { return map[string]string{envKey: mustKeyStr(t)}[k] }
	if _, err := newEncSource("http://example.com/x.enc", env); err == nil {
		t.Error("plain http to a remote host accepted")
	}
	if _, err := newEncSource("http://127.0.0.1:9/x.enc", env); err != nil {
		t.Errorf("localhost http refused: %v", err)
	}
	if _, err := newEncSource("https://example.com/x.enc", func(string) string { return "" }); err == nil || !strings.Contains(err.Error(), envKey) {
		t.Errorf("missing key not reported: %v", err)
	}
	for raw, want := range map[string]bool{
		"http://localhost/x.enc":                true,
		"http://localhost:8080/x.enc":           true,
		"http://127.0.0.1:8080?a=1":             true,
		"http://[::1]:8080/x.enc":               true,
		"http://127.0.0.1#frag":                 true,
		"http://localhost.evil/x.enc":           false,
		"http://example.com?a=http://localhost": false,
		"https://localhost/x.enc":               false,
		"ftp://localhost/x.enc":                 false,
	} {
		if got := isLocalhostURL(raw); got != want {
			t.Errorf("isLocalhostURL(%q) = %v, want %v", raw, got, want)
		}
	}
}

func mustKeyStr(t *testing.T) string {
	s, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLiveReloadFromURL(t *testing.T) {
	keyStr := mustKeyStr(t)
	key, _ := parseKey(keyStr)
	var blob atomic.Pointer[[]byte]
	publish := func(k []byte, yaml []byte, v uint64) {
		b, err := Encrypt(k, yaml, v)
		if err != nil {
			t.Fatal(err)
		}
		blob.Store(&b)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(*blob.Load()) }))
	defer up.Close()
	publish(key, testYAML("first"), 10)

	src, err := newEncSource(up.URL+"/tools.enc", func(k string) string { return map[string]string{envKey: keyStr}[k] })
	if err != nil {
		t.Fatal(err)
	}
	data, v, err := src.Fetch()
	if err != nil || v != 10 {
		t.Fatal(v, err)
	}
	cfg, err := ParseConfig(data, "x")
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	live := NewLive(rt, src, v)
	has := func(name string) bool { _, ok := live.rt.Load().Tools[name]; return ok }
	if !has("first") {
		t.Fatal("first config not loaded")
	}

	publish(key, testYAML("second"), 11)
	live.Reload()
	if !has("second") || has("first") {
		t.Error("newer config not applied")
	}
	publish(key, testYAML("old"), 5)
	live.Reload()
	if has("old") || !has("second") {
		t.Error("older version was applied")
	}
	publish(mustKey(t), testYAML("forged"), 99)
	live.Reload()
	if has("forged") || !has("second") {
		t.Error("config under another key was applied")
	}
	publish(key, []byte("version: 1\ntools: []\n"), 12)
	live.Reload()
	if !has("second") {
		t.Error("invalid config replaced a good one")
	}
	publish(key, testYAML("third"), 13)
	live.Reload()
	if !has("third") {
		t.Error("recovery after a bad config failed")
	}
}

func TestEncryptCommandChecksConfigAndWritesFile(t *testing.T) {
	dir := t.TempDir()
	keyStr := mustKeyStr(t)
	env := func(k string) string { return map[string]string{envKey: keyStr}[k] }
	in, out := filepath.Join(dir, "tools.yaml"), filepath.Join(dir, "tools.enc")
	os.WriteFile(in, []byte("version: 2\n"), 0o600)
	if err := runEncrypt(in, out, "", 0, env); err == nil {
		t.Error("invalid config was encrypted")
	}
	os.WriteFile(in, testYAML("a"), 0o600)
	if err := runEncrypt(in, out, "", 3, env); err != nil {
		t.Fatal(err)
	}
	src, err := newEncSource(out, env)
	if err != nil {
		t.Fatal(err)
	}
	if pt, v, err := src.Fetch(); err != nil || v != 3 || !bytes.Contains(pt, []byte("name: a")) {
		t.Fatalf("%q %d %v", pt, v, err)
	}
}

func TestEncryptMakesAndReusesKeyFile(t *testing.T) {
	dir := t.TempDir()
	in, out := filepath.Join(dir, "tools.yaml"), filepath.Join(dir, "tools.enc")
	keyFile := filepath.Join(dir, "tools.key")
	none := func(string) string { return "" }
	os.WriteFile(in, testYAML("a"), 0o600)

	if err := runEncrypt(in, out, keyFile, 1, none); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(keyFile)
	if err != nil {
		t.Fatal("key file was not made:", err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("key file mode %v, want 0600", st.Mode().Perm())
	}
	first, _ := os.ReadFile(keyFile)

	// A second run reuses the key, so the server key stays valid.
	os.WriteFile(in, testYAML("b"), 0o600)
	if err := runEncrypt(in, out, keyFile, 2, none); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(keyFile); !bytes.Equal(first, again) {
		t.Error("key file was overwritten")
	}
	env := func(k string) string { return map[string]string{envKey: string(first)}[k] }
	src, err := newEncSource(out, env)
	if err != nil {
		t.Fatal(err)
	}
	if pt, v, err := src.Fetch(); err != nil || v != 2 || !bytes.Contains(pt, []byte("name: b")) {
		t.Fatalf("%q %d %v", pt, v, err)
	}

	// The environment variable takes priority over the key file.
	other := mustKeyStr(t)
	if err := runEncrypt(in, out, keyFile, 3, func(k string) string { return map[string]string{envKey: other}[k] }); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(keyFile); !bytes.Equal(first, after) {
		t.Error("key file changed although the env key was used")
	}

	// A bad config must not leave a new key file behind.
	bad := filepath.Join(dir, "bad.key")
	os.WriteFile(in, []byte("version: 2\n"), 0o600)
	if err := runEncrypt(in, out, bad, 4, none); err == nil {
		t.Error("invalid config was encrypted")
	}
	if _, err := os.Stat(bad); err == nil {
		t.Error("key file made for a config that was rejected")
	}

	// A corrupt key file is an error, not a silent new key.
	os.WriteFile(in, testYAML("c"), 0o600)
	os.WriteFile(bad, []byte("nope"), 0o600)
	if err := runEncrypt(in, out, bad, 5, none); err == nil {
		t.Error("corrupt key file accepted")
	}
}
