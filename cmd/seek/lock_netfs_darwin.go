package main

import "golang.org/x/sys/unix"

// onNetworkFS reports whether path is on a network or FUSE file system: NFS,
// SMB, WebDAV, AFP, or FUSE. A lock there can fail to exclude another host,
// and no local event reports a release on another client. A stat error
// reports false.
func onNetworkFS(path string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return false
	}
	switch unix.ByteSliceToString(st.Fstypename[:]) {
	case "nfs", "smbfs", "webdav", "afpfs", "osxfuse", "macfuse", "fuse":
		return true
	}
	return false
}
