package pbsproto

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// MagicFixedIndex is the .fidx magic (file-formats.html).
var MagicFixedIndex = [8]byte{47, 127, 65, 237, 145, 253, 15, 205}

// FixedIndexHeaderLen is one page.
const FixedIndexHeaderLen = 4096

// FixedIndex is a parsed .fidx file. All numbers are little-endian:
// magic[8] uuid[16] ctime i64 index_csum[32] size u64 chunk_size u64
// reserved[4016], then one 32-byte digest per chunk.
type FixedIndex struct {
	UUID      [16]byte
	CTime     int64
	Size      uint64
	ChunkSize uint64
	Digests   [][32]byte
}

// Csum is SHA-256(digest1 || digest2 || ...).
func (f *FixedIndex) Csum() [32]byte { return IndexCsum(f.Digests) }

// IndexCsum is the checksum PBS stores in fixed indexes and manifests.
func IndexCsum(digests [][32]byte) [32]byte {
	h := sha256.New()
	for i := range digests {
		h.Write(digests[i][:])
	}
	var d [32]byte
	h.Sum(d[:0])
	return d
}

// ChunkCount returns ceil(size / chunkSize).
func ChunkCount(size, chunkSize uint64) uint64 { return (size + chunkSize - 1) / chunkSize }

// Encode writes the index file (PBS writes indexes itself; used by tests).
func (f *FixedIndex) Encode() []byte {
	out := make([]byte, FixedIndexHeaderLen+32*len(f.Digests))
	copy(out, MagicFixedIndex[:])
	copy(out[8:24], f.UUID[:])
	binary.LittleEndian.PutUint64(out[24:32], uint64(f.CTime))
	cs := f.Csum()
	copy(out[32:64], cs[:])
	binary.LittleEndian.PutUint64(out[64:72], f.Size)
	binary.LittleEndian.PutUint64(out[72:80], f.ChunkSize)
	for i, d := range f.Digests {
		copy(out[FixedIndexHeaderLen+32*i:], d[:])
	}
	return out
}

// ParseFixedIndex decodes and verifies an index file.
func ParseFixedIndex(b []byte) (*FixedIndex, error) {
	if len(b) < FixedIndexHeaderLen {
		return nil, errors.New("fixed index too short")
	}
	if [8]byte(b[:8]) != MagicFixedIndex {
		return nil, errors.New("not a fixed index (bad magic)")
	}
	f := &FixedIndex{
		CTime:     int64(binary.LittleEndian.Uint64(b[24:32])),
		Size:      binary.LittleEndian.Uint64(b[64:72]),
		ChunkSize: binary.LittleEndian.Uint64(b[72:80]),
	}
	copy(f.UUID[:], b[8:24])
	if f.ChunkSize == 0 {
		return nil, errors.New("fixed index chunk size 0")
	}
	n := ChunkCount(f.Size, f.ChunkSize)
	body := b[FixedIndexHeaderLen:]
	if uint64(len(body)) != 32*n {
		return nil, fmt.Errorf("fixed index has %d digest bytes, want %d", len(body), 32*n)
	}
	f.Digests = make([][32]byte, n)
	for i := range f.Digests {
		copy(f.Digests[i][:], body[32*i:])
	}
	if [32]byte(b[32:64]) != f.Csum() {
		return nil, errors.New("fixed index checksum mismatch")
	}
	return f, nil
}
