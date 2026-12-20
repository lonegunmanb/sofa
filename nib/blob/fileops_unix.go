//go:build !windows

package blob

import "os"

// openBlobFile opens path for reading. POSIX rename replaces the directory
// entry while existing readers keep streaming the old inode, so no special
// sharing mode is required.
func openBlobFile(path string) (*os.File, error) {
	//nolint:gosec // G304: path is built from a ValidateKey-validated key under the store root
	return os.Open(path)
}

func renameFilePlatform(oldpath, newpath string) error {
	return os.Rename(oldpath, newpath)
}

func isTransientRenamePlatformError(error) bool {
	// os.ErrPermission already covers POSIX EACCES/EPERM.
	return false
}
