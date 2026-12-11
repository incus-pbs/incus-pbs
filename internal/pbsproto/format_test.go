package pbsproto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"strings"
	"testing"

	"golang.org/x/crypto/scrypt"
)

func testCrypt(t *testing.T) *Crypt {
	t.Helper()
	key := bytes.Repeat([]byte{0x42}, 32)
	c, err := NewCrypt(key)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestBlobRoundTrip(t *testing.T) {
	compressible := bytes.Repeat([]byte("incus-pbs "), 10000)
	random := make([]byte, 5000)
	_, _ = rand.Read(random)
	c := testCrypt(t)
	cases := []struct {
		name     string
		data     []byte
		c        *Crypt
		compress bool
		magic    [8]byte
	}{
		{"plain", random, nil, false, MagicBlobUncompressed},
		{"plain-incompressible", random, nil, true, MagicBlobUncompressed},
		{"compressed", compressible, nil, true, MagicBlobCompressed},
		{"encrypted", random, c, true, MagicBlobEncryptedUncompressed},
		{"encrypted-compressed", compressible, c, true, MagicBlobEncryptedCompressed},
		{"empty", nil, nil, true, MagicBlobUncompressed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := EncodeBlob(tc.data, tc.c, tc.compress)
			if err != nil {
				t.Fatal(err)
			}
			if [8]byte(b[:8]) != tc.magic {
				t.Fatalf("magic %v, want %v", b[:8], tc.magic)
			}
			hdr := 12
			if tc.c != nil {
				hdr = 44
			}
			if got := binary.LittleEndian.Uint32(b[8:12]); got != crc32.ChecksumIEEE(b[hdr:]) {
				t.Fatal("crc does not cover the payload after the header")
			}
			if tc.magic == MagicBlobUncompressed && !bytes.Equal(b[12:], tc.data) {
				t.Fatal("uncompressed payload not stored verbatim")
			}
			out, err := DecodeBlob(b, tc.c)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out, tc.data) {
				t.Fatal("round trip mismatch")
			}
		})
	}
}

func TestBlobCorruption(t *testing.T) {
	b, _ := EncodeBlob([]byte("hello world"), nil, false)
	b[len(b)-1] ^= 1
	if _, err := DecodeBlob(b, nil); err == nil || !strings.Contains(err.Error(), "crc32") {
		t.Fatalf("want crc error, got %v", err)
	}
	c := testCrypt(t)
	e, _ := EncodeBlob([]byte("secret"), c, false)
	if _, err := DecodeBlob(e, nil); err == nil {
		t.Fatal("decoded encrypted blob without key")
	}
	other, _ := NewCrypt(bytes.Repeat([]byte{1}, 32))
	if _, err := DecodeBlob(e, other); err == nil {
		t.Fatal("decoded with wrong key")
	}
	// Tampering with the tag is caught by GCM even though the CRC (which
	// does not cover IV and tag) still matches.
	e[30] ^= 1
	if _, err := DecodeBlob(e, c); err == nil {
		t.Fatal("tampered tag accepted")
	}
}

func TestEncryptedBlobLayout(t *testing.T) {
	c := testCrypt(t)
	data := []byte("0123456789abcdef-layout")
	b, err := EncodeBlob(data, c, false)
	if err != nil {
		t.Fatal(err)
	}
	// Independently decrypt: magic(8) crc(4) iv(16) tag(16) ciphertext.
	block, _ := aes.NewCipher(bytes.Repeat([]byte{0x42}, 32))
	gcm, _ := cipher.NewGCMWithNonceSize(block, 16)
	pt, err := gcm.Open(nil, b[12:28], append(append([]byte{}, b[44:]...), b[28:44]...), nil)
	if err != nil || !bytes.Equal(pt, data) {
		t.Fatalf("layout mismatch: %v", err)
	}
	if len(b) != 44+len(data) {
		t.Fatalf("len %d", len(b))
	}
}

func TestDigest(t *testing.T) {
	data := []byte("chunk")
	if Digest(nil, data) != sha256.Sum256(data) {
		t.Fatal("unencrypted digest must be plain sha256")
	}
	c := testCrypt(t)
	want := sha256.Sum256(append(append([]byte{}, data...), c.idKey[:]...))
	if Digest(c, data) != want {
		t.Fatal("keyed digest")
	}
	if Digest(c, data) == Digest(nil, data) {
		t.Fatal("keyed digest equals plain digest")
	}
}

func TestFixedIndexRoundTrip(t *testing.T) {
	f := &FixedIndex{CTime: 1700000000, Size: 3*ChunkSize + 100, ChunkSize: ChunkSize}
	copy(f.UUID[:], "0123456789abcdef")
	for i := 0; i < 4; i++ {
		f.Digests = append(f.Digests, sha256.Sum256([]byte{byte(i)}))
	}
	b := f.Encode()
	if len(b) != 4096+4*32 {
		t.Fatalf("len %d", len(b))
	}
	if !bytes.Equal(b[:8], MagicFixedIndex[:]) || binary.LittleEndian.Uint64(b[64:]) != f.Size ||
		binary.LittleEndian.Uint64(b[72:]) != ChunkSize || int64(binary.LittleEndian.Uint64(b[24:])) != f.CTime {
		t.Fatal("header layout")
	}
	h := sha256.New()
	for _, d := range f.Digests {
		h.Write(d[:])
	}
	if !bytes.Equal(b[32:64], h.Sum(nil)) {
		t.Fatal("index_csum")
	}
	g, err := ParseFixedIndex(b)
	if err != nil {
		t.Fatal(err)
	}
	if g.Size != f.Size || g.UUID != f.UUID || len(g.Digests) != 4 || g.Digests[3] != f.Digests[3] {
		t.Fatal("parse mismatch")
	}
	b[4096] ^= 1
	if _, err := ParseFixedIndex(b); err == nil {
		t.Fatal("checksum not verified")
	}
	if _, err := ParseFixedIndex(b[:4096+3*32]); err == nil {
		t.Fatal("truncated index accepted")
	}
}

func TestManifestSignature(t *testing.T) {
	c := testCrypt(t)
	c.Fingerprint = "aa:bb"
	m := &Manifest{BackupType: "vm", BackupID: "100", BackupTime: 1700000000,
		Files: []FileInfo{{Filename: "drive.img.fidx", CryptMode: CryptEncrypt, Size: 1 << 30, Csum: strings.Repeat("ab", 32)}}}
	if err := m.Sign(c); err != nil {
		t.Fatal(err)
	}
	raw, _ := m.Encode()
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	if generic["unprotected"].(map[string]any)["key-fingerprint"] != "aa:bb" {
		t.Fatal("fingerprint not in unprotected")
	}
	canon, _ := m.signedBytes()
	wantCanon := `{"backup-id":"100","backup-time":1700000000,"backup-type":"vm","files":[{"crypt-mode":"encrypt","csum":"` +
		strings.Repeat("ab", 32) + `","filename":"drive.img.fidx","size":1073741824}]}`
	if string(canon) != wantCanon {
		t.Fatalf("canonical json\n got %s\nwant %s", canon, wantCanon)
	}
	m2, err := ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := m2.Verify(c); err != nil {
		t.Fatal(err)
	}
	m2.Unprotected["note"] = "unsigned data may change"
	if err := m2.Verify(c); err != nil {
		t.Fatal(err)
	}
	m2.Files[0].Size++
	if err := m2.Verify(c); err == nil {
		t.Fatal("tampered manifest verified")
	}
}

func TestKeyFiles(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	want, _ := NewCrypt(key)
	none := `{"kdf":null,"created":"2026-01-01T00:00:00+00:00","modified":"2026-01-01T00:00:00+00:00","data":"` +
		base64.StdEncoding.EncodeToString(key) + `","fingerprint":"11:22"}`
	c, err := ParseKeyFile([]byte(none), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.key != want.key || c.idKey != want.idKey || c.Fingerprint != "11:22" {
		t.Fatal("kdf none")
	}

	pw := []byte("secret")
	salt := []byte("0123456789abcdef0123456789abcdef")
	wrap := func(derived []byte) string {
		block, _ := aes.NewCipher(derived)
		gcm, _ := cipher.NewGCMWithNonceSize(block, 16)
		iv := bytes.Repeat([]byte{9}, 16)
		sealed := gcm.Seal(nil, iv, key, nil)
		data := append(append(append([]byte{}, iv...), sealed[32:]...), sealed[:32]...)
		return base64.StdEncoding.EncodeToString(data)
	}
	dk, _ := scrypt.Key(pw, salt, 1<<10, 8, 1, 32)
	sc := `{"kdf":{"Scrypt":{"n":1024,"r":8,"p":1,"salt":"` + base64.StdEncoding.EncodeToString(salt) +
		`"}},"created":"2026-01-01T00:00:00Z","modified":"2026-01-01T00:00:00Z","data":"` + wrap(dk) + `"}`
	c, err = ParseKeyFile([]byte(sc), pw)
	if err != nil {
		t.Fatal(err)
	}
	if c.key != want.key {
		t.Fatal("scrypt key")
	}
	if _, err := ParseKeyFile([]byte(sc), []byte("wrong")); err == nil {
		t.Fatal("wrong password accepted")
	}
	if _, err := ParseKeyFile([]byte(sc), nil); err == nil {
		t.Fatal("missing password accepted")
	}
}

func TestParseRepository(t *testing.T) {
	cases := map[string]Repository{
		"store":                          {AuthID: "root@pam", Host: "localhost", Port: 8007, Store: "store"},
		"pbs.example:store":              {AuthID: "root@pam", Host: "pbs.example", Port: 8007, Store: "store"},
		"backup@pbs!incus@10.0.0.5:test": {AuthID: "backup@pbs!incus", Host: "10.0.0.5", Port: 8007, Store: "test"},
		"u@pbs@host:8008:ds":             {AuthID: "u@pbs", Host: "host", Port: 8008, Store: "ds"},
		"u@pbs!t@[fd00::1]:ds":           {AuthID: "u@pbs!t", Host: "fd00::1", Port: 8007, Store: "ds"},
		"u@pbs!t@[fd00::1]:8009:ds":      {AuthID: "u@pbs!t", Host: "fd00::1", Port: 8009, Store: "ds"},
	}
	for in, want := range cases {
		got, err := ParseRepository(in)
		if err != nil || got != want {
			t.Errorf("%s: got %+v %v, want %+v", in, got, err, want)
		}
	}
}
