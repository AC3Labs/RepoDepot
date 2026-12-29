package spec

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

// The server talks to agents over TLS. Agents have no certificate anyone
// could check, so the agent proves who it is with the machine's token: it
// signs the fingerprint of the certificate it is serving. The server sends
// nothing secret until that checks out, and then accepts only that
// certificate. Someone in the middle has a different certificate and can't
// sign for it without the token.

// Identity is GET /api/identity?nonce=… on an agent (no token needed).
type Identity struct {
	Proof string `json:"proof"`
}

// Fingerprint names a certificate.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// IdentityProof ties a certificate to the machine's token and the server's
// one-off number.
func IdentityProof(token, nonce, fingerprint string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("repodepot-agent-identity\n" + nonce + "\n" + fingerprint))
	return hex.EncodeToString(mac.Sum(nil))
}
