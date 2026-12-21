package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	encMagic        = "RTMCFG01"
	envKey          = "RESTTOMCP_SERVERLESS_KEY"
	envKeyPrevious  = "RESTTOMCP_SERVERLESS_KEY_PREVIOUS"
	envAuth         = "RESTTOMCP_SERVERLESS_AUTH"
	envPoll         = "RESTTOMCP_SERVERLESS_POLL"
	defaultPoll     = 30 * time.Second
	minPoll         = 5 * time.Second
	maxConfigBytes  = 1 << 20
	encHeaderLength = len(encMagic) + 8 + 12
)

func isEncryptedSpec(spec string) bool {
	return isURL(spec) || strings.HasSuffix(spec, ".enc")
}

func isURL(spec string) bool {
	return strings.HasPrefix(spec, "https://") || strings.HasPrefix(spec, "http://")
}

func parseKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if k, err := enc.DecodeString(s); err == nil && len(k) == 32 {
			return k, nil
		}
	}
	return nil, errors.New("the key must be 32 random bytes, base64 encoded (make one with: resttomcp keygen)")
}

func GenerateKey() (string, error) {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(k), nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func Encrypt(key, plaintext []byte, version uint64) ([]byte, error) {
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	hdr := make([]byte, len(encMagic)+8, encHeaderLength)
	copy(hdr, encMagic)
	binary.BigEndian.PutUint64(hdr[len(encMagic):], version)
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append(hdr, nonce...)
	return g.Seal(out, nonce, plaintext, hdr), nil
}

func Decrypt(keys [][]byte, blob []byte) ([]byte, uint64, error) {
	if len(blob) < encHeaderLength+16 || string(blob[:len(encMagic)]) != encMagic {
		return nil, 0, errors.New("not an encrypted resttomcp config (wrong format or the download failed)")
	}
	hdr := blob[:len(encMagic)+8]
	version := binary.BigEndian.Uint64(hdr[len(encMagic):])
	nonce := blob[len(hdr):encHeaderLength]
	for _, k := range keys {
		g, err := newGCM(k)
		if err != nil {
			return nil, 0, err
		}
		if pt, err := g.Open(nil, nonce, blob[encHeaderLength:], hdr); err == nil {
			return pt, version, nil
		}
	}
	return nil, 0, fmt.Errorf("cannot decrypt the config: it was not encrypted with %s (or %s) or it was altered", envKey, envKeyPrevious)
}

type encSource struct {
	spec   string
	keys   [][]byte
	auth   string
	client *http.Client
	poll   time.Duration
}

func newEncSource(spec string, getenv func(string) string) (*encSource, error) {
	s := &encSource{spec: spec, auth: getenv(envAuth), poll: defaultPoll}
	if isURL(spec) {
		if !strings.HasPrefix(spec, "https://") && !isLocalhostURL(spec) {
			return nil, fmt.Errorf("--config %s: use https:// (http is only allowed for localhost)", spec)
		}
		s.client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) > 3 {
				return errors.New("too many redirects")
			}
			if r.URL.Scheme != "https" && !isLocalhostURL(r.URL.String()) {
				return fmt.Errorf("refusing redirect to %s", r.URL.Scheme)
			}
			return nil
		}}
	}
	for _, name := range []string{envKey, envKeyPrevious} {
		v := getenv(name)
		if v == "" {
			if name == envKey {
				return nil, fmt.Errorf("--config %s is encrypted, so %s must hold its key (make one with: resttomcp keygen)", spec, envKey)
			}
			continue
		}
		k, err := parseKey(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		s.keys = append(s.keys, k)
	}
	if v := getenv(envPoll); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < minPoll {
			return nil, fmt.Errorf("%s must be a duration of at least %s, like 30s", envPoll, minPoll)
		}
		s.poll = d
	}
	return s, nil
}

func isLocalhostURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return false
	}
	return isLoopbackHost(u.Hostname())
}

func (s *encSource) Fetch() ([]byte, uint64, error) {
	blob, err := s.read()
	if err != nil {
		return nil, 0, err
	}
	return Decrypt(s.keys, blob)
}

func (s *encSource) read() ([]byte, error) {
	if !isURL(s.spec) {
		return os.ReadFile(s.spec)
	}
	req, err := http.NewRequest(http.MethodGet, s.spec, nil)
	if err != nil {
		return nil, err
	}
	if s.auth != "" {
		req.Header.Set("Authorization", s.auth)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching config: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching config: %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxConfigBytes {
		return nil, fmt.Errorf("encrypted config is larger than %d bytes", maxConfigBytes)
	}
	return b, nil
}

func runKeygen() error {
	k, err := GenerateKey()
	if err != nil {
		return err
	}
	fmt.Println(k)
	return nil
}

// encryptionKey picks the key for encrypt. The environment variable wins; then
// an existing key file; otherwise a new key is made and saved to keyFile, so a
// first run needs no separate keygen step. A key file is never overwritten.
func encryptionKey(keyFile string, getenv func(string) string) (key []byte, created bool, err error) {
	if v := getenv(envKey); strings.TrimSpace(v) != "" {
		key, err = parseKey(v)
		if err != nil {
			err = fmt.Errorf("%s: %w", envKey, err)
		}
		return key, false, err
	}
	if keyFile == "" {
		return nil, false, fmt.Errorf("%s is not set (make a key with: resttomcp keygen)", envKey)
	}
	if b, rerr := os.ReadFile(keyFile); rerr == nil {
		key, err = parseKey(string(b))
		if err != nil {
			err = fmt.Errorf("%s: %w", keyFile, err)
		}
		return key, false, err
	} else if !errors.Is(rerr, fs.ErrNotExist) {
		return nil, false, rerr
	}
	k, err := GenerateKey()
	if err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(keyFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, false, err
	}
	if _, err = f.WriteString(k + "\n"); err != nil {
		f.Close()
		return nil, false, err
	}
	if err = f.Close(); err != nil {
		return nil, false, err
	}
	key, err = parseKey(k)
	return key, true, err
}

func runEncrypt(in, out, keyFile string, version uint64, getenv func(string) string) error {
	pt, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	if _, err := ParseConfig(pt, in); err != nil {
		return err
	}
	key, created, err := encryptionKey(keyFile, getenv)
	if err != nil {
		return err
	}
	if version == 0 {
		version = uint64(time.Now().Unix())
	}
	blob, err := Encrypt(key, pt, version)
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, blob, 0o644); err != nil {
		return err
	}
	if created {
		fmt.Fprintf(os.Stderr, "made a new key and saved it to %s. Keep it secret and do not commit it.\n", keyFile)
		fmt.Fprintf(os.Stderr, "The server needs the same key: set %s to the contents of %s\n", envKey, keyFile)
	}
	fmt.Fprintf(os.Stderr, "wrote %s (version %d); upload it to the URL the server uses as --config\n", out, version)
	return nil
}

func runDecrypt(in string, getenv func(string) string) error {
	s, err := newEncSource(in, getenv)
	if err != nil {
		return err
	}
	pt, version, err := s.Fetch()
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "version %d\n", version)
	_, err = os.Stdout.Write(pt)
	return err
}
