package pbsproto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/scrypt"
)

// Crypt holds the AES-256 key of an encrypted backup and the derived
// identity key that keys chunk digests and manifest signatures.
//
// Documented: encrypted chunk digests are SHA-256 over the plaintext
// "concatenated with the encryption key" (technical overview). The exact
// derivation of that key material was established by observation against
// chunks, manifests and key files written by the official client (PBS 4.2):
// id_key = PBKDF2-HMAC-SHA256(enc_key, "_id_key", 10 rounds, 32 bytes),
// digest = SHA-256(plaintext || id_key), signature = HMAC-SHA256(id_key, msg).
type Crypt struct {
	key         [32]byte
	idKey       [32]byte
	Fingerprint string // as stored in the key file ("" if absent)
	aead        cipher.AEAD
}

// NewCrypt derives the identity key from a raw 32-byte AES key.
func NewCrypt(key []byte) (*Crypt, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("encryption key must be 32 bytes, got %d", len(key))
	}
	c := &Crypt{}
	copy(c.key[:], key)
	id, err := pbkdf2.Key(sha256.New, string(key), []byte("_id_key"), 10, 32)
	if err != nil {
		return nil, err
	}
	copy(c.idKey[:], id)
	block, err := aes.NewCipher(c.key[:])
	if err != nil {
		return nil, err
	}
	if c.aead, err = cipher.NewGCMWithNonceSize(block, 16); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Crypt) gcm() (cipher.AEAD, error) {
	if c.aead == nil {
		return nil, errors.New("crypt not initialised")
	}
	return c.aead, nil
}

// Digest returns the chunk digest: SHA-256(data) without a key, otherwise
// SHA-256(data || id_key).
func Digest(c *Crypt, data []byte) [32]byte {
	h := sha256.New()
	h.Write(data)
	if c != nil {
		h.Write(c.idKey[:])
	}
	var d [32]byte
	h.Sum(d[:0])
	return d
}

// Sign returns the manifest signature over msg.
func (c *Crypt) Sign(msg []byte) [32]byte {
	m := hmac.New(sha256.New, c.idKey[:])
	m.Write(msg)
	var d [32]byte
	m.Sum(d[:0])
	return d
}

// KeyFile is the JSON key file written by `proxmox-backup-client key create`.
type KeyFile struct {
	KDF         json.RawMessage `json:"kdf"`
	Created     time.Time       `json:"created"`
	Modified    time.Time       `json:"modified"`
	Data        string          `json:"data"`
	Fingerprint string          `json:"fingerprint,omitempty"`
}

type kdfScrypt struct {
	N    uint64 `json:"n"`
	R    uint64 `json:"r"`
	P    uint64 `json:"p"`
	Salt string `json:"salt"`
}

type kdfPBKDF2 struct {
	Iter uint64 `json:"iter"`
	Salt string `json:"salt"`
}

// LoadKeyFile reads a key file. password is only needed for scrypt/pbkdf2
// protected keys; the key is then stored as IV(16) || tag(16) || AES-GCM
// ciphertext(32), encrypted with the KDF output.
func LoadKeyFile(path string, password []byte) (*Crypt, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseKeyFile(b, password)
}

// ParseKeyFile is LoadKeyFile on bytes.
func ParseKeyFile(b []byte, password []byte) (*Crypt, error) {
	var kf KeyFile
	if err := json.Unmarshal(b, &kf); err != nil {
		return nil, fmt.Errorf("key file: %w", err)
	}
	data, err := decodeB64(kf.Data)
	if err != nil {
		return nil, fmt.Errorf("key file data: %w", err)
	}
	kdf := strings.TrimSpace(string(kf.KDF))
	var key []byte
	switch {
	case kdf == "" || kdf == "null" || kdf == `"None"` || kdf == `"none"`:
		key = data
	default:
		var k map[string]json.RawMessage
		if err := json.Unmarshal(kf.KDF, &k); err != nil {
			return nil, fmt.Errorf("key file kdf: %w", err)
		}
		if len(password) == 0 {
			return nil, errors.New("key file is password protected, no password given")
		}
		var derived []byte
		if raw, ok := k["Scrypt"]; ok {
			var s kdfScrypt
			if err := json.Unmarshal(raw, &s); err != nil {
				return nil, err
			}
			salt, err := decodeB64(s.Salt)
			if err != nil {
				return nil, err
			}
			if derived, err = scrypt.Key(password, salt, int(s.N), int(s.R), int(s.P), 32); err != nil {
				return nil, err
			}
		} else if raw, ok := k["PBKDF2"]; ok {
			var p kdfPBKDF2
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			salt, err := decodeB64(p.Salt)
			if err != nil {
				return nil, err
			}
			if derived, err = pbkdf2.Key(sha256.New, string(password), salt, int(p.Iter), 32); err != nil {
				return nil, err
			}
		} else {
			return nil, fmt.Errorf("unsupported key derivation %s", kdf)
		}
		if len(data) < 32 {
			return nil, errors.New("key file data too short")
		}
		block, err := aes.NewCipher(derived)
		if err != nil {
			return nil, err
		}
		gcm, err := cipher.NewGCMWithNonceSize(block, 16)
		if err != nil {
			return nil, err
		}
		iv, tag, ct := data[:16], data[16:32], data[32:]
		if key, err = gcm.Open(nil, iv, append(append([]byte{}, ct...), tag...), nil); err != nil {
			return nil, errors.New("unable to decrypt key (wrong password?)")
		}
	}
	c, err := NewCrypt(key)
	if err != nil {
		return nil, err
	}
	c.Fingerprint = kf.Fingerprint
	return c, nil
}

func decodeB64(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

func hexDigest(d [32]byte) string { return hex.EncodeToString(d[:]) }
