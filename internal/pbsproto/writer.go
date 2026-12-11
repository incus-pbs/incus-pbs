package pbsproto

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
)

// ChunkSize of image archives (same as libproxmox-backup-qemu).
const ChunkSize = 4 << 20

// appendBatch is the number of digests per PUT fixed_index.
const appendBatch = 512

// Options for an image backup session (a snapshot of type "vm").
type Options struct {
	Repository  string
	Namespace   string
	BackupID    string
	BackupTime  int64
	Secret      string
	KeyFile     string // "" = unencrypted
	KeyPassword []byte // for scrypt/pbkdf2 key files
	Fingerprint string
	// Uploaders is the number of concurrent chunk uploads (default 4).
	Uploaders int
}

// DeviceState is what the writer remembers about the last image it wrote
// for a device, so the next session only reuses an index it wrote itself.
type DeviceState struct {
	Csum      string `json:"csum"`
	Size      uint64 `json:"size"`
	CryptMode string `json:"crypt_mode"`
}

// State is persisted between processes (like proxmox_export_state).
type State struct {
	Version int                    `json:"version"`
	Devices map[string]DeviceState `json:"devices"` // key: backup-id/device
}

const stateVersion = 1

// Writer holds the cross-session state.
type Writer struct {
	mu    sync.Mutex
	state State
}

// NewWriter returns a writer with empty state.
func NewWriter() *Writer {
	return &Writer{state: State{Version: stateVersion, Devices: map[string]DeviceState{}}}
}

// ImportState loads state written by ExportState. Foreign or unknown data
// (e.g. state of libproxmox-backup-qemu) is ignored: the next backup is full.
func (w *Writer) ImportState(b []byte) error {
	var st State
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := json.Unmarshal(b, &st); err != nil || st.Version != stateVersion || st.Devices == nil {
		w.state = State{Version: stateVersion, Devices: map[string]DeviceState{}}
		return nil
	}
	w.state = st
	return nil
}

// ExportState serializes the state.
func (w *Writer) ExportState() ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return json.Marshal(w.state)
}

type image struct {
	device  string
	archive string
	wid     uint64
	size    uint64
	digests [][32]byte
	set     []bool
	closed  bool
}

type upload struct {
	wid    uint64
	digest [32]byte
	data   []byte
}

// Session writes one snapshot vm/<id>/<time>.
type Session struct {
	w        *Writer
	o        Options
	ctx      context.Context
	cancel   context.CancelFunc
	conn     *Conn
	crypt    *Crypt
	prev     *Manifest // previous snapshot's manifest (nil: none)
	images   []*image
	files    []FileInfo
	known    map[[32]byte]bool // chunks the server accepts in this session
	zero     []byte
	zeroDig  [32]byte
	jobs     chan upload
	wg       sync.WaitGroup
	errMu    sync.Mutex
	err      error
	pending  map[string]DeviceState
	finished bool
	closed   bool
}

func (s *Session) cryptMode() string {
	if s.crypt != nil {
		return CryptEncrypt
	}
	return CryptNone
}

// Open connects and starts a backup session.
func (w *Writer) Open(o Options) (*Session, error) {
	if o.Uploaders <= 0 {
		o.Uploaders = 4
	}
	s := &Session{w: w, o: o, known: map[[32]byte]bool{}, pending: map[string]DeviceState{}}
	if o.KeyFile != "" {
		pw := o.KeyPassword
		if len(pw) == 0 {
			pw = []byte(os.Getenv("PBS_ENCRYPTION_PASSWORD"))
		}
		c, err := LoadKeyFile(o.KeyFile, pw)
		if err != nil {
			return nil, fmt.Errorf("encryption key: %w", err)
		}
		s.crypt = c
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	conn, err := ConnectBackup(s.ctx, ConnectOptions{
		Repository: o.Repository, Namespace: o.Namespace, Secret: o.Secret, Fingerprint: o.Fingerprint,
		BackupType: "vm", BackupID: o.BackupID, BackupTime: o.BackupTime,
	})
	if err != nil {
		s.cancel()
		return nil, err
	}
	s.conn = conn
	if _, ok, err := conn.PreviousBackupTime(s.ctx); err != nil {
		s.Close()
		return nil, err
	} else if ok {
		if b, err := conn.Previous(s.ctx, ManifestName); err == nil {
			if raw, err := DecodeBlob(b, nil); err == nil {
				if m, err := ParseManifest(raw); err == nil && m.Verify(s.crypt) == nil {
					s.prev = m
				}
			}
		}
	}
	s.zero = make([]byte, ChunkSize)
	s.zeroDig = Digest(s.crypt, s.zero)
	s.jobs = make(chan upload, o.Uploaders*2)
	for range o.Uploaders {
		go s.uploader()
	}
	return s, nil
}

// HasPrevious reports whether a readable previous manifest was found.
func (s *Session) HasPrevious() bool { return s.prev != nil }

func (s *Session) setErr(err error) {
	s.errMu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.errMu.Unlock()
}

func (s *Session) firstErr() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

func (s *Session) uploader() {
	for j := range s.jobs {
		if s.firstErr() == nil {
			blob, err := EncodeBlob(j.data, s.crypt, true)
			if err == nil {
				err = s.conn.UploadFixedChunk(s.ctx, j.wid, j.digest, len(j.data), blob)
			}
			if err != nil {
				s.setErr(err)
			}
		}
		s.wg.Done()
	}
}

func stateKey(id, device string) string { return id + "/" + device }

// CanIncremental reports whether the previous snapshot holds an index for
// device that this writer wrote (same checksum, size and crypt mode).
func (s *Session) CanIncremental(device string, size uint64) bool {
	if s.prev == nil {
		return false
	}
	f, ok := s.prev.File(device + ".img.fidx")
	if !ok || f.Size != size || f.CryptMode != s.cryptMode() {
		return false
	}
	s.w.mu.Lock()
	st, ok := s.w.state.Devices[stateKey(s.o.BackupID, device)]
	s.w.mu.Unlock()
	return ok && st.Csum == f.Csum && st.Size == size && st.CryptMode == s.cryptMode()
}

// RegisterImage creates <device>.img.fidx. With incremental, the previous
// index is downloaded and its digests are kept for chunks not written.
func (s *Session) RegisterImage(device string, size uint64, incremental bool) (uint8, error) {
	if len(s.images) >= 255 {
		return 0, errors.New("too many images")
	}
	if incremental && !s.CanIncremental(device, size) {
		return 0, fmt.Errorf("%s: no matching previous index for an incremental backup", device)
	}
	im := &image{device: device, archive: device + ".img.fidx", size: size}
	n := ChunkCount(size, ChunkSize)
	if incremental {
		b, err := s.conn.Previous(s.ctx, im.archive)
		if err != nil {
			return 0, err
		}
		prev, err := ParseFixedIndex(b)
		if err != nil {
			return 0, fmt.Errorf("previous %s: %w", im.archive, err)
		}
		f, _ := s.prev.File(im.archive)
		if hex.EncodeToString(func() []byte { c := prev.Csum(); return c[:] }()) != f.Csum ||
			prev.Size != size || prev.ChunkSize != ChunkSize || uint64(len(prev.Digests)) != n {
			return 0, fmt.Errorf("previous %s does not match its manifest entry", im.archive)
		}
		im.digests = prev.Digests
		im.set = make([]bool, n)
		for i := range im.set {
			im.set[i] = true
			s.known[im.digests[i]] = true
		}
	} else {
		im.digests = make([][32]byte, n)
		im.set = make([]bool, n)
	}
	wid, err := s.conn.CreateFixedIndex(s.ctx, im.archive, size)
	if err != nil {
		return 0, err
	}
	im.wid = wid
	s.images = append(s.images, im)
	return uint8(len(s.images) - 1), nil
}

// Write stores one chunk at a chunk-aligned offset. data == nil is the zero
// chunk (full size only). It returns true when the chunk is uploaded.
func (s *Session) Write(dev uint8, offset uint64, data []byte, size uint64) (bool, error) {
	if err := s.firstErr(); err != nil {
		return false, err
	}
	if int(dev) >= len(s.images) || s.images[dev].closed {
		return false, fmt.Errorf("write to unknown or closed image %d", dev)
	}
	im := s.images[dev]
	if offset%ChunkSize != 0 || offset >= im.size {
		return false, fmt.Errorf("write at bad offset %d", offset)
	}
	idx := offset / ChunkSize
	want := min(uint64(ChunkSize), im.size-offset)
	var d [32]byte
	if data == nil {
		if size != ChunkSize || want != ChunkSize {
			return false, errors.New("zero chunk must be full size")
		}
		data, d = s.zero, s.zeroDig
	} else {
		if uint64(len(data)) != size || size != want {
			return false, fmt.Errorf("chunk at %d: %d bytes, want %d", offset, len(data), want)
		}
		d = Digest(s.crypt, data)
	}
	im.digests[idx], im.set[idx] = d, true
	if s.known[d] {
		return false, nil
	}
	s.known[d] = true
	s.wg.Add(1)
	job := upload{wid: im.wid, digest: d, data: data}
	if &data[0] != &s.zero[0] {
		job.data = append([]byte(nil), data...) // the caller reuses its buffer
	}
	select {
	case s.jobs <- job:
	case <-s.ctx.Done():
		s.wg.Done()
		return false, s.ctx.Err()
	}
	return true, nil
}

// CloseImage waits for uploads, writes the digest list and closes the index.
func (s *Session) CloseImage(dev uint8) error {
	if int(dev) >= len(s.images) || s.images[dev].closed {
		return fmt.Errorf("close of unknown or closed image %d", dev)
	}
	im := s.images[dev]
	s.wg.Wait()
	if err := s.firstErr(); err != nil {
		return err
	}
	for i, ok := range im.set {
		if !ok {
			return fmt.Errorf("%s: chunk %d was never written", im.archive, i)
		}
	}
	for start := 0; start < len(im.digests); start += appendBatch {
		end := min(start+appendBatch, len(im.digests))
		ds := make([]string, 0, end-start)
		offs := make([]uint64, 0, end-start)
		for i := start; i < end; i++ {
			ds = append(ds, hex.EncodeToString(im.digests[i][:]))
			offs = append(offs, uint64(i)*ChunkSize)
		}
		if err := s.conn.AppendFixedIndex(s.ctx, im.wid, ds, offs); err != nil {
			return err
		}
	}
	csum := IndexCsum(im.digests)
	if err := s.conn.CloseFixedIndex(s.ctx, im.wid, uint64(len(im.digests)), im.size, csum); err != nil {
		return err
	}
	im.closed = true
	s.files = append(s.files, FileInfo{Filename: im.archive, CryptMode: s.cryptMode(), Size: im.size, Csum: hex.EncodeToString(csum[:])})
	s.pending[stateKey(s.o.BackupID, im.device)] = DeviceState{Csum: hex.EncodeToString(csum[:]), Size: im.size, CryptMode: s.cryptMode()}
	return nil
}

// AddConfig uploads "<name>.blob" (encrypted with the session key).
func (s *Session) AddConfig(name string, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	file := name + ".blob"
	if strings.ContainsAny(name, "/\\") || file == ManifestName {
		return fmt.Errorf("bad blob name %q", name)
	}
	blob, err := EncodeBlob(data, s.crypt, true)
	if err != nil {
		return err
	}
	if err := s.conn.UploadBlob(s.ctx, file, blob); err != nil {
		return err
	}
	sum := sha256.Sum256(blob)
	s.files = append(s.files, FileInfo{Filename: file, CryptMode: s.cryptMode(), Size: uint64(len(blob)), Csum: hex.EncodeToString(sum[:])})
	return nil
}

// Finish uploads the manifest and commits the snapshot.
func (s *Session) Finish() error {
	s.wg.Wait()
	if err := s.firstErr(); err != nil {
		return err
	}
	for _, im := range s.images {
		if !im.closed {
			return fmt.Errorf("%s not closed", im.archive)
		}
	}
	m := &Manifest{BackupType: "vm", BackupID: s.o.BackupID, BackupTime: s.o.BackupTime, Files: s.files,
		Unprotected: map[string]any{}}
	if err := m.Sign(s.crypt); err != nil {
		return err
	}
	raw, err := m.Encode()
	if err != nil {
		return err
	}
	blob, err := EncodeBlob(raw, nil, true)
	if err != nil {
		return err
	}
	if err := s.conn.UploadBlob(s.ctx, ManifestName, blob); err != nil {
		return err
	}
	if err := s.conn.Finish(s.ctx); err != nil {
		return err
	}
	s.finished = true
	s.w.mu.Lock()
	for k, v := range s.pending {
		s.w.state.Devices[k] = v
	}
	s.w.mu.Unlock()
	return nil
}

// Abort drops the connection; the server discards the unfinished snapshot.
// Safe to call from another goroutine while a call is pending.
func (s *Session) Abort(reason string) {
	s.setErr(errors.New("aborted: " + reason))
	s.cancel()
	if s.conn != nil {
		_ = s.conn.Close()
	}
}

// Close releases the session (aborting it if Finish did not succeed).
func (s *Session) Close() {
	if s.closed {
		return
	}
	s.closed = true
	s.cancel()
	if s.jobs != nil {
		s.wg.Wait()
		close(s.jobs)
	}
	if s.conn != nil {
		_ = s.conn.Close()
	}
}
