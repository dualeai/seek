package main

import "golang.org/x/sys/unix"

// Linux statfs f_type magic numbers of network file systems. The list includes
// FUSE, because sshfs, rclone, and other FUSE file systems act as network file
// systems do. They give no flock guarantee and no atomic rename across clients,
// and their mtimes can skew. Docker Desktop shares host folders through its own
// file system (fakeowner over virtiofs), and 9p shares also cross a kernel. A
// lock there does not exclude a process on the other side.
const (
	nfsSuperMagic           = 0x6969
	smbSuperMagic           = 0x517B
	smb2MagicNum            = 0xFE534D42
	cifsMagicNum            = 0xFF534D42
	fuseSuperMagic          = 0x65735546
	dockerDesktopShareMagic = 0x6A656A63 // fakeowner over virtiofs (Docker Desktop bind mount)
	v9fsMagic               = 0x01021997 // 9p (QEMU, Lima, WSL)
)

// onNetworkFS reports whether path is on a file system with one of the magic
// numbers above. A lock there can fail to exclude another host, and no local
// event reports a release on another client. A stat error reports false.
func onNetworkFS(path string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return false
	}
	switch uint32(st.Type) {
	case nfsSuperMagic, smbSuperMagic, smb2MagicNum, cifsMagicNum, fuseSuperMagic, dockerDesktopShareMagic, v9fsMagic:
		return true
	}
	return false
}
