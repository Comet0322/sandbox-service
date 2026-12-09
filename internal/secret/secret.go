// Package secret derives every token the service hands out from one master
// secret, so no replica stores them: a pod's bootstrap token, an
// incarnation's execd token, a pod's credential and a client's route token.
// It also seals a create's env at rest.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Keys holds the master secret and the payload key.
type Keys struct {
	master []byte
	aead   cipher.AEAD
}

// New makes Keys. payload is hashed to an AES-256 key.
func New(master, payload []byte) (*Keys, error) {
	if len(master) < 32 || len(payload) < 32 {
		return nil, errors.New("secret: keys must be at least 32 bytes")
	}
	k := sha256.Sum256(payload)
	block, err := aes.NewCipher(k[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Keys{master: append([]byte{}, master...), aead: aead}, nil
}

func (k *Keys) derive(parts ...string) string {
	m := hmac.New(sha256.New, k.master)
	for _, p := range parts {
		m.Write([]byte(p))
		m.Write([]byte{0})
	}
	return hex.EncodeToString(m.Sum(nil))
}

// Bootstrap is a pod's bootstrap token: execd accepts it until the pod is
// bound. The pod holds only its hash (BootstrapVerifier).
func (k *Keys) Bootstrap(pod string) string { return k.derive("bootstrap", pod) }

// BootstrapVerifier is the value of EXECD_ACCESS_TOKEN for the pod.
func (k *Keys) BootstrapVerifier(pod string) string { return Hash(k.Bootstrap(pod)) }

// Execd is the execd token of a sandbox's incarnation.
func (k *Keys) Execd(sandbox string, generation int) string {
	return k.derive("execd", sandbox, strconv.Itoa(generation))
}

// SnapshotExecd is the internal sidecar token for one sandbox incarnation.
func (k *Keys) SnapshotExecd(sandbox string, generation int) string {
	return k.derive("snapshot-execd", sandbox, strconv.Itoa(generation))
}

// Credential is the credential a pod's workload gets in its environment.
func (k *Keys) Credential(pod string) string { return "sbc_" + k.derive("credential", pod) }

// Hash is execd's "sha256:<hex>" form of a token.
func Hash(ticket string) string {
	s := sha256.Sum256([]byte(ticket))
	return "sha256:" + hex.EncodeToString(s[:])
}

// Route is a client's token for one port of one sandbox, as the gateway
// checks it: client, sandbox and port in clear, then their MAC.
func (k *Keys) Route(client, sandbox string, port int) string {
	payload := client + "|" + sandbox + "|" + strconv.Itoa(port)
	mac := k.derive("route", payload)
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + mac
}

// ParseRoute checks a route token and returns what it opens.
func (k *Keys) ParseRoute(ticket string) (client, sandbox string, port int, err error) {
	enc, mac, ok := strings.Cut(ticket, ".")
	if !ok {
		return "", "", 0, errors.New("malformed route token")
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return "", "", 0, errors.New("malformed route token")
	}
	payload := string(raw)
	if !hmac.Equal([]byte(mac), []byte(k.derive("route", payload))) {
		return "", "", 0, errors.New("route token does not verify")
	}
	parts := strings.Split(payload, "|")
	if len(parts) != 3 {
		return "", "", 0, errors.New("malformed route token")
	}
	port, err = strconv.Atoi(parts[2])
	if err != nil {
		return "", "", 0, errors.New("malformed route token")
	}
	return parts[0], parts[1], port, nil
}

// egressPrefix marks a proxy token.
const egressPrefix = "sbe_"

// Egress is a pod's egress proxy token: the pod in clear, then its MAC. A
// pod serves at most one generation, so it names one incarnation.
func (k *Keys) Egress(pod string) string {
	return egressPrefix + pod + "." + k.derive("egress", pod)
}

// ParseEgress checks a proxy token and returns its pod.
func (k *Keys) ParseEgress(ticket string) (pod string, err error) {
	rest, ok := strings.CutPrefix(ticket, egressPrefix)
	if !ok {
		return "", errors.New("malformed proxy token")
	}
	i := strings.LastIndexByte(rest, '.')
	if i <= 0 {
		return "", errors.New("malformed proxy token")
	}
	pod, mac := rest[:i], rest[i+1:]
	if !hmac.Equal([]byte(mac), []byte(k.derive("egress", pod))) {
		return "", errors.New("proxy token does not verify")
	}
	return pod, nil
}

// Seal encrypts plaintext, bound to aad (the sandbox ID).
func (k *Keys) Seal(plaintext []byte, aad string) ([]byte, error) {
	nonce := make([]byte, k.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return k.aead.Seal(nonce, nonce, plaintext, []byte(aad)), nil
}

// Open decrypts what Seal made with the same aad.
func (k *Keys) Open(sealed []byte, aad string) ([]byte, error) {
	n := k.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("secret: sealed value too short")
	}
	out, err := k.aead.Open(nil, sealed[:n], sealed[n:], []byte(aad))
	if err != nil {
		return nil, fmt.Errorf("secret: open: %w", err)
	}
	return out, nil
}

// RandomID is a random lowercase hex identifier of n bytes.
func RandomID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
