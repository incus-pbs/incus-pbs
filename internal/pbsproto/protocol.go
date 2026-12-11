package pbsproto

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strconv"
)

// Backup-protocol calls (relative paths on the upgraded HTTP/2 connection).
// Endpoint names are documented in backup-protocol.html; parameter names
// were confirmed against a PBS 4.x server.

// PreviousBackupTime returns the time of the previous snapshot in the group
// (ok=false when there is none).
func (c *Conn) PreviousBackupTime(ctx context.Context) (t int64, ok bool, err error) {
	var v *int64
	if err := c.call(ctx, "GET", "previous_backup_time", nil, nil, &v); err != nil {
		return 0, false, err
	}
	if v == nil {
		return 0, false, nil
	}
	return *v, true, nil
}

// Previous downloads an archive of the previous snapshot. For an index the
// server also accepts its chunks as known in this session, so they can be
// referenced without being uploaded again.
func (c *Conn) Previous(ctx context.Context, archive string) ([]byte, error) {
	return c.do(ctx, "GET", "previous", url.Values{"archive-name": {archive}}, "", nil)
}

// CreateFixedIndex opens a .fidx writer and returns its id.
func (c *Conn) CreateFixedIndex(ctx context.Context, archive string, size uint64) (uint64, error) {
	var wid uint64
	err := c.call(ctx, "POST", "fixed_index", url.Values{
		"archive-name": {archive},
		"size":         {strconv.FormatUint(size, 10)},
	}, nil, &wid)
	return wid, err
}

// UploadFixedChunk uploads one encoded chunk blob.
func (c *Conn) UploadFixedChunk(ctx context.Context, wid uint64, digest [32]byte, size int, blob []byte) error {
	_, err := c.do(ctx, "POST", "fixed_chunk", url.Values{
		"wid":          {strconv.FormatUint(wid, 10)},
		"digest":       {hex.EncodeToString(digest[:])},
		"size":         {strconv.Itoa(size)},
		"encoded-size": {strconv.Itoa(len(blob))},
	}, "application/octet-stream", blob)
	return err
}

// AppendFixedIndex sets digests at byte offsets (chunks must be known).
func (c *Conn) AppendFixedIndex(ctx context.Context, wid uint64, digests []string, offsets []uint64) error {
	return c.call(ctx, "PUT", "fixed_index", nil, map[string]any{
		"wid":         wid,
		"digest-list": digests,
		"offset-list": offsets,
	}, nil)
}

// CloseFixedIndex finishes an index; csum is SHA-256 over all digests.
func (c *Conn) CloseFixedIndex(ctx context.Context, wid, chunkCount, size uint64, csum [32]byte) error {
	return c.call(ctx, "POST", "fixed_close", url.Values{
		"wid":         {strconv.FormatUint(wid, 10)},
		"chunk-count": {strconv.FormatUint(chunkCount, 10)},
		"size":        {strconv.FormatUint(size, 10)},
		"csum":        {hex.EncodeToString(csum[:])},
	}, nil, nil)
}

// UploadBlob stores an encoded blob as file name (must end in .blob).
func (c *Conn) UploadBlob(ctx context.Context, name string, blob []byte) error {
	_, err := c.do(ctx, "POST", "blob", url.Values{
		"file-name":    {name},
		"encoded-size": {strconv.Itoa(len(blob))},
	}, "application/octet-stream", blob)
	return err
}

// Finish commits the snapshot (the manifest must be uploaded before).
func (c *Conn) Finish(ctx context.Context) error {
	var v json.RawMessage
	return c.call(ctx, "POST", "finish", nil, nil, &v)
}
