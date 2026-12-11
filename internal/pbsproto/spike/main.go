// Command spike exercises the native PBS writer against a real server.
// It is a test tool for the testenv, not part of incus-pbs.
//
//	spike backup  -repo R -ns NS -id ID -secret-file F [-fingerprint FP] [-keyfile K]
//	              -state S -image FILE [-dirty-from OLDFILE] [-time T]
//	spike inspect -keyfile K FILE...   (decode blobs/chunks/indexes, check chunk digests)
//	spike probe -repo R -ns NS -id ID -secret-file F -fingerprint FP -device D
//	              (which chunks may an index reference without uploading them?)
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/incus-pbs/incus-pbs/internal/pbsproto"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: spike backup|inspect ...")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "backup":
		err = backup(os.Args[2:])
	case "inspect":
		err = inspect(os.Args[2:])
	case "probe":
		err = probe(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %s", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func backup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	repo := fs.String("repo", "", "repository")
	ns := fs.String("ns", "", "namespace")
	id := fs.String("id", "", "backup id")
	secretFile := fs.String("secret-file", "", "token secret / password file")
	fp := fs.String("fingerprint", "", "server fingerprint")
	keyfile := fs.String("keyfile", "", "encryption key file")
	statePath := fs.String("state", "", "state file")
	img := fs.String("image", "", "image file")
	dirtyFrom := fs.String("dirty-from", "", "previous image: write only chunks that differ (simulated CBT)")
	device := fs.String("device", "drive", "archive base name")
	btime := fs.Int64("time", 0, "backup time (default now)")
	config := fs.String("config", "", "optional file added as <name>.blob")
	_ = fs.Parse(args)

	secret, err := os.ReadFile(*secretFile)
	if err != nil {
		return err
	}
	w := pbsproto.NewWriter()
	if b, err := os.ReadFile(*statePath); err == nil {
		_ = w.ImportState(b)
	}
	if *btime == 0 {
		*btime = time.Now().Unix()
	}
	f, err := os.Open(*img)
	if err != nil {
		return err
	}
	defer f.Close()
	st, _ := f.Stat()
	size := uint64(st.Size())

	t0 := time.Now()
	s, err := w.Open(pbsproto.Options{Repository: *repo, Namespace: *ns, BackupID: *id, BackupTime: *btime,
		Secret: strings.TrimSpace(string(secret)), KeyFile: *keyfile, Fingerprint: *fp})
	if err != nil {
		return err
	}
	defer s.Close()
	incremental := *dirtyFrom != "" && s.CanIncremental(*device, size)
	fmt.Printf("has_previous=%v incremental=%v\n", s.HasPrevious(), incremental)
	dev, err := s.RegisterImage(*device, size, incremental)
	if err != nil {
		return err
	}
	var old *os.File
	if incremental {
		if old, err = os.Open(*dirtyFrom); err != nil {
			return err
		}
		defer old.Close()
	}
	buf := make([]byte, pbsproto.ChunkSize)
	obuf := make([]byte, pbsproto.ChunkSize)
	var written, uploaded, zero int
	for off := uint64(0); off < size; off += pbsproto.ChunkSize {
		n := min(uint64(pbsproto.ChunkSize), size-off)
		if _, err := f.ReadAt(buf[:n], int64(off)); err != nil && err != io.EOF {
			return err
		}
		if old != nil {
			m, _ := old.ReadAt(obuf[:n], int64(off))
			if uint64(m) == n && bytes.Equal(buf[:n], obuf[:n]) {
				continue
			}
		}
		data := buf[:n]
		if n == pbsproto.ChunkSize && allZero(data) {
			data = nil
			zero++
		}
		up, err := s.Write(dev, off, data, n)
		if err != nil {
			return err
		}
		written++
		if up {
			uploaded++
		}
	}
	if err := s.CloseImage(dev); err != nil {
		return err
	}
	if *config != "" {
		b, err := os.ReadFile(*config)
		if err != nil {
			return err
		}
		if err := s.AddConfig(filepath.Base(*config), b); err != nil {
			return err
		}
	}
	if err := s.Finish(); err != nil {
		return err
	}
	b, _ := w.ExportState()
	if err := os.WriteFile(*statePath, b, 0o600); err != nil {
		return err
	}
	fmt.Printf("snapshot=vm/%s/%s chunks=%d written=%d zero=%d uploaded=%d seconds=%.1f\n", *id,
		time.Unix(*btime, 0).UTC().Format(time.RFC3339), pbsproto.ChunkCount(size, pbsproto.ChunkSize),
		written, zero, uploaded, time.Since(t0).Seconds())
	return nil
}

func allZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}

func inspect(args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ExitOnError)
	keyfile := fs.String("keyfile", "", "encryption key file")
	_ = fs.Parse(args)
	var c *pbsproto.Crypt
	if *keyfile != "" {
		var err error
		if c, err = pbsproto.LoadKeyFile(*keyfile, []byte(os.Getenv("PBS_ENCRYPTION_PASSWORD"))); err != nil {
			return err
		}
	}
	for _, p := range fs.Args() {
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if len(b) >= 8 && [8]byte(b[:8]) == pbsproto.MagicFixedIndex {
			fi, err := pbsproto.ParseFixedIndex(b)
			if err != nil {
				fmt.Printf("%s: fidx error %v\n", p, err)
				continue
			}
			cs := fi.Csum()
			fmt.Printf("%s: fidx size=%d chunk_size=%d chunks=%d csum=%x ctime=%d\n", p, fi.Size, fi.ChunkSize, len(fi.Digests), cs, fi.CTime)
			continue
		}
		info, err := pbsproto.InspectBlob(b)
		if err != nil {
			fmt.Printf("%s: %v\n", p, err)
			continue
		}
		data, err := pbsproto.DecodeBlob(b, c)
		if err != nil {
			fmt.Printf("%s: blob %+v decode error %v\n", p, info, err)
			continue
		}
		name := filepath.Base(p)
		d := pbsproto.Digest(c, data)
		plain := sha256.Sum256(data)
		match := ""
		if len(name) == 64 {
			match = fmt.Sprintf(" digest_ok=%v plain_sha_ok=%v", hex.EncodeToString(d[:]) == name, hex.EncodeToString(plain[:]) == name)
		}
		fmt.Printf("%s: blob %+v len=%d%s\n", p, info, len(data), match)
		if strings.HasSuffix(name, ".json.blob") || strings.HasSuffix(name, "index.json") {
			fmt.Println(string(data))
			if m, err := pbsproto.ParseManifest(data); err == nil && c != nil {
				fmt.Printf("signature_ok=%v\n", m.Verify(c) == nil)
			}
		}
	}
	return nil
}

// probe checks which digests PUT fixed_index accepts in a fresh session of
// an existing group whose last snapshot has <device>.img.fidx. The session
// is never finished, so nothing is stored.
func probe(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	repo := fs.String("repo", "", "repository")
	ns := fs.String("ns", "", "namespace")
	id := fs.String("id", "", "backup id")
	secretFile := fs.String("secret-file", "", "token secret file")
	fp := fs.String("fingerprint", "", "server fingerprint")
	device := fs.String("device", "drive", "archive base name")
	_ = fs.Parse(args)
	secret, err := os.ReadFile(*secretFile)
	if err != nil {
		return err
	}
	ctx := context.Background()
	c, err := pbsproto.ConnectBackup(ctx, pbsproto.ConnectOptions{Repository: *repo, Namespace: *ns, Secret: strings.TrimSpace(string(secret)),
		Fingerprint: *fp, BackupType: "vm", BackupID: *id, BackupTime: time.Now().Unix()})
	if err != nil {
		return err
	}
	defer c.Close()
	// The previous index is read from the datastore path given in PROBE_PREV
	// (root on the PBS host), so the session itself has not downloaded it yet.
	b, err := os.ReadFile(os.Getenv("PROBE_PREV"))
	if err != nil {
		return err
	}
	prev, err := pbsproto.ParseFixedIndex(b)
	if err != nil {
		return err
	}
	archive := *device + ".img.fidx"
	wid, err := c.CreateFixedIndex(ctx, archive, prev.Size)
	if err != nil {
		return err
	}
	try := func(what string, d [32]byte) {
		err := c.AppendFixedIndex(ctx, wid, []string{hex.EncodeToString(d[:])}, []uint64{0})
		fmt.Printf("%-55s accepted=%v %v\n", what, err == nil, err)
	}
	try("random digest", sha256.Sum256([]byte(time.Now().String())))
	try("chunk of previous index, before GET previous", prev.Digests[0])
	if _, err := c.Previous(ctx, archive); err != nil {
		return err
	}
	try("chunk of previous index, after GET previous", prev.Digests[0])
	return nil
}
