package pbsproto

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// ManifestName is the manifest archive of every snapshot.
const ManifestName = "index.json.blob"

// Crypt modes of manifest file entries.
const (
	CryptNone    = "none"
	CryptEncrypt = "encrypt"
)

// FileInfo is one archive in the manifest.
type FileInfo struct {
	Filename  string `json:"filename"`
	CryptMode string `json:"crypt-mode"`
	Size      uint64 `json:"size"`
	Csum      string `json:"csum"`
}

// Manifest is index.json. Fields observed in manifests written by the
// official client; "unprotected" is excluded from the signature.
type Manifest struct {
	BackupType  string         `json:"backup-type"`
	BackupID    string         `json:"backup-id"`
	BackupTime  int64          `json:"backup-time"`
	Files       []FileInfo     `json:"files"`
	Unprotected map[string]any `json:"unprotected"`
	Signature   string         `json:"signature,omitempty"`
}

// signedBytes is the canonical JSON (sorted keys, no whitespace) of the
// manifest without "unprotected" and "signature".
func (m *Manifest) signedBytes() ([]byte, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var v map[string]any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	delete(v, "unprotected")
	delete(v, "signature")
	var buf bytes.Buffer
	if err := canonicalJSON(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// canonicalJSON writes v with object keys sorted and no whitespace.
func canonicalJSON(buf *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			buf.Write(kb)
			buf.WriteByte(':')
			if err := canonicalJSON(buf, t[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	case []any:
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := canonicalJSON(buf, e); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	default:
		enc := json.NewEncoder(buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(t); err != nil {
			return err
		}
		buf.Truncate(buf.Len() - 1) // Encode appends '\n'
	}
	return nil
}

// Sign sets the signature (and key fingerprint) for encrypted backups.
func (m *Manifest) Sign(c *Crypt) error {
	if c == nil {
		m.Signature = ""
		return nil
	}
	if c.Fingerprint != "" {
		if m.Unprotected == nil {
			m.Unprotected = map[string]any{}
		}
		m.Unprotected["key-fingerprint"] = c.Fingerprint
	}
	b, err := m.signedBytes()
	if err != nil {
		return err
	}
	s := c.Sign(b)
	m.Signature = hex.EncodeToString(s[:])
	return nil
}

// Verify checks the signature against c (nil: requires no signature).
func (m *Manifest) Verify(c *Crypt) error {
	if c == nil {
		return nil
	}
	if m.Signature == "" {
		return errors.New("manifest is not signed")
	}
	b, err := m.signedBytes()
	if err != nil {
		return err
	}
	s := c.Sign(b)
	if hex.EncodeToString(s[:]) != m.Signature {
		return errors.New("manifest signature mismatch (different encryption key?)")
	}
	return nil
}

// File returns the entry for name.
func (m *Manifest) File(name string) (FileInfo, bool) {
	for _, f := range m.Files {
		if f.Filename == name {
			return f, true
		}
	}
	return FileInfo{}, false
}

// ParseManifest decodes index.json.
func ParseManifest(b []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	return &m, nil
}

// Encode returns the manifest JSON.
func (m *Manifest) Encode() ([]byte, error) {
	if m.Unprotected == nil {
		m.Unprotected = map[string]any{}
	}
	return json.MarshalIndent(m, "", "  ")
}
