package backup

import (
	"github.com/incus-pbs/incus-pbs/internal/pbsproto"
	"github.com/incus-pbs/incus-pbs/internal/pbsqemu"
)

// nativeBackend writes block images with the built-in Go implementation of
// the PBS backup protocol (backup.block_writer: native) instead of
// libproxmox-backup-qemu. Its chain state is kept in BlockState.NativeState.
type nativeBackend struct{ w *pbsproto.Writer }

var defaultNative = &nativeBackend{w: pbsproto.NewWriter()}

func (*nativeBackend) Load() error                    { return nil }
func (*nativeBackend) Version() string                { return "native-go" }
func (n *nativeBackend) ImportState(b []byte) error   { return n.w.ImportState(b) }
func (n *nativeBackend) ExportState() ([]byte, error) { return n.w.ExportState() }
func (n *nativeBackend) Open(o pbsqemu.Options) (BlockSession, error) {
	s, err := n.w.Open(pbsproto.Options{
		Repository: o.Repository, Namespace: o.Namespace, BackupID: o.BackupID, BackupTime: o.BackupTime,
		Secret: o.Password, KeyFile: o.KeyFile, Fingerprint: o.Fingerprint,
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}
