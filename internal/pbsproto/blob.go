// Package pbsproto is a native Go writer for Proxmox Backup Server image
// backups (fixed index archives, data blobs and the snapshot manifest) over
// the PBS backup protocol (HTTP/2 after an upgrade of GET /api2/json/backup).
//
// It is written from the public PBS documentation (backup protocol, file
// formats, technical overview) and from observing what a PBS 4.x server
// accepts and what the official client restores. No PBS source code is used.
package pbsproto

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// Blob magic numbers (file-formats.html, "Data Blob Format").
var (
	MagicBlobUncompressed          = [8]byte{66, 171, 56, 7, 190, 131, 112, 161}
	MagicBlobCompressed            = [8]byte{49, 185, 88, 66, 111, 182, 163, 127}
	MagicBlobEncryptedUncompressed = [8]byte{123, 103, 133, 190, 34, 45, 76, 240}
	MagicBlobEncryptedCompressed   = [8]byte{230, 89, 27, 191, 11, 191, 216, 11}
)

const (
	blobHeaderLen          = 8 + 4           // magic, crc32
	blobEncryptedHeaderLen = 8 + 4 + 16 + 16 // magic, crc32, iv, tag
	// MaxBlobSize is the documented upper bound of blob payloads.
	MaxBlobSize = 16 << 20
)

var (
	zEncOnce sync.Once
	zEnc     *zstd.Encoder
	zDecOnce sync.Once
	zDec     *zstd.Decoder
)

func encoder() *zstd.Encoder {
	zEncOnce.Do(func() {
		zEnc, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	})
	return zEnc
}

func decoder() *zstd.Decoder {
	zDecOnce.Do(func() {
		zDec, _ = zstd.NewReader(nil, zstd.WithDecoderMaxMemory(64<<20), zstd.WithDecoderConcurrency(0))
	})
	return zDec
}

// EncodeBlob encodes data as a data blob. With compress, the zstd form is
// used only when it is smaller. With c != nil the (possibly compressed)
// payload is encrypted with AES-256-GCM and a random 16-byte IV.
//
// The CRC32 (IEEE, little-endian) covers everything after the header, i.e.
// the stored (compressed and/or encrypted) payload.
func EncodeBlob(data []byte, c *Crypt, compress bool) ([]byte, error) {
	if len(data) > MaxBlobSize {
		return nil, fmt.Errorf("blob payload %d bytes exceeds %d", len(data), MaxBlobSize)
	}
	payload, compressed := data, false
	if compress {
		z := encoder().EncodeAll(data, make([]byte, 0, len(data)/2))
		if len(z) < len(data) {
			payload, compressed = z, true
		}
	}
	if c == nil {
		magic := MagicBlobUncompressed
		if compressed {
			magic = MagicBlobCompressed
		}
		out := make([]byte, blobHeaderLen+len(payload))
		copy(out, magic[:])
		copy(out[blobHeaderLen:], payload)
		binary.LittleEndian.PutUint32(out[8:12], crc32.ChecksumIEEE(out[blobHeaderLen:]))
		return out, nil
	}
	magic := MagicBlobEncryptedUncompressed
	if compressed {
		magic = MagicBlobEncryptedCompressed
	}
	var iv [16]byte
	if _, err := io.ReadFull(rand.Reader, iv[:]); err != nil {
		return nil, err
	}
	gcm, err := c.gcm()
	if err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, iv[:], payload, nil) // ciphertext || tag
	ct, tag := sealed[:len(sealed)-16], sealed[len(sealed)-16:]
	out := make([]byte, blobEncryptedHeaderLen+len(ct))
	copy(out, magic[:])
	copy(out[12:28], iv[:])
	copy(out[28:44], tag)
	copy(out[blobEncryptedHeaderLen:], ct)
	binary.LittleEndian.PutUint32(out[8:12], crc32.ChecksumIEEE(out[blobEncryptedHeaderLen:]))
	return out, nil
}

// BlobInfo describes an encoded blob.
type BlobInfo struct {
	Encrypted  bool
	Compressed bool
}

// InspectBlob checks magic and CRC32 of an encoded blob.
func InspectBlob(b []byte) (BlobInfo, error) {
	if len(b) < blobHeaderLen {
		return BlobInfo{}, errors.New("blob too short")
	}
	var m [8]byte
	copy(m[:], b)
	var info BlobInfo
	hdr := blobHeaderLen
	switch m {
	case MagicBlobUncompressed:
	case MagicBlobCompressed:
		info.Compressed = true
	case MagicBlobEncryptedUncompressed:
		info.Encrypted, hdr = true, blobEncryptedHeaderLen
	case MagicBlobEncryptedCompressed:
		info.Encrypted, info.Compressed, hdr = true, true, blobEncryptedHeaderLen
	default:
		return info, fmt.Errorf("unknown blob magic %v", m)
	}
	if len(b) < hdr {
		return info, errors.New("blob too short")
	}
	if got, want := crc32.ChecksumIEEE(b[hdr:]), binary.LittleEndian.Uint32(b[8:12]); got != want {
		return info, fmt.Errorf("blob crc32 mismatch: %08x != %08x", got, want)
	}
	return info, nil
}

// DecodeBlob verifies and decodes a blob. Encrypted blobs need c.
func DecodeBlob(b []byte, c *Crypt) ([]byte, error) {
	info, err := InspectBlob(b)
	if err != nil {
		return nil, err
	}
	payload := b[blobHeaderLen:]
	if info.Encrypted {
		if c == nil {
			return nil, errors.New("blob is encrypted, no key given")
		}
		gcm, err := c.gcm()
		if err != nil {
			return nil, err
		}
		iv, tag, ct := b[12:28], b[28:44], b[blobEncryptedHeaderLen:]
		sealed := make([]byte, 0, len(ct)+16)
		sealed = append(append(sealed, ct...), tag...)
		payload, err = gcm.Open(nil, iv, sealed, nil)
		if err != nil {
			return nil, fmt.Errorf("blob decryption: %w", err)
		}
	}
	if info.Compressed {
		return decoder().DecodeAll(payload, nil)
	}
	return bytes.Clone(payload), nil
}
