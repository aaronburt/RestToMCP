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
	"net/http"
	"os"
	"strings"
	"time"
)

// Encrypted config, for hosts with no persistent disk (Cloud Run and the like).
// The config is encrypted with AES-256-GCM and published to a URL or file; the
// server holds only the key, in its environment. GCM only decrypts a file made
// with the same key, so a file that opens was made by someone holding the key
// (authentic) and is unreadable to anyone else. The key is never in the config.
//
// File layout: magic (8) | version (8, big endian) | nonce (12) | ciphertext+tag.
// Magic and version are authenticated, so the version cannot be altered, and
// the server refuses to apply a version that is not newer than the running one.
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

// isEncryptedSpec says whether a --config value is an encrypted config: an
// https URL (http only for localhost) or a local path ending in .enc.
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

// GenerateKey returns a new random key in the form the env vars take.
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

// Encrypt seals plaintext under key, recording version.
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

// Decrypt opens blob with the first key that works and returns the plaintext
// and the version it was published as.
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

// encSource fetches and decrypts the config from its URL or .enc file.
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

func isLocalhostURL(u string) bool {
	rest, ok := strings.CutPrefix(u, "http://")
	if !ok {
		return false
	}
	host, _, _ := strings.Cut(rest, "/")
	return isLoopback(host) || isLoopback(host+":0")
}

// Fetch returns the decrypted config text and its version.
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

// keygen, encrypt and decrypt are the publishing side, run on your machine.
func runKeygen() error {
	k, err := GenerateKey()
	if err != nil {
		return err
	}
	fmt.Println(k)
	return nil
}

func runEncrypt(in, out string, version uint64, getenv func(string) string) error {
	key, err := parseKey(getenv(envKey))
	if err != nil {
		return fmt.Errorf("%s: %w", envKey, err)
	}
	pt, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	if _, err := ParseConfig(pt, in); err != nil { // never publish a config the server would reject
		return err
	}
	if version == 0 {
		version = uint64(time.Now().Unix()) // grows with every upload, with no counter to keep
	}
	blob, err := Encrypt(key, pt, version)
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, blob, 0o644); err != nil {
		return err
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
