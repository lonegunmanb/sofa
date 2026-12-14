package blob

import (
	"errors"
	"os"
	"time"
)

// Bounded rename retry budget. The Windows filesystem can transiently reject a
// rename with ERROR_ACCESS_DENIED or ERROR_SHARING_VIOLATION while another
// process (an antivirus scanner, an indexer, or a reader that opened the target
// without FILE_SHARE_DELETE) still holds a handle. The same errors surface as
// os.ErrPermission on every platform, so the retry loop is shared.
const (
	renameMaxAttempts    = 20
	renameInitialBackoff = 2 * time.Millisecond
	renameMaxBackoff     = 25 * time.Millisecond
)

// renameFileHook is the injectable filesystem seam used by commitStagedPair.
// Production code always uses renameFilePlatform; tests replace it to prove the
// retry and permanent-failure paths without depending on real file locks.
var renameFileHook = renameFilePlatform

// renameSleepHook keeps retry tests fast while production uses time.Sleep.
var renameSleepHook = time.Sleep

// renameFile atomically replaces newpath with oldpath, retrying transient
// permission and sharing errors with a short bounded exponential backoff.
func renameFile(oldpath, newpath string) error {
	return retryRename(renameFileHook, renameSleepHook, oldpath, newpath)
}

func retryRename(rename func(string, string) error, sleep func(time.Duration), oldpath, newpath string) error {
	var err error
	backoff := renameInitialBackoff
	for attempt := 0; attempt < renameMaxAttempts; attempt++ {
		err = rename(oldpath, newpath)
		if err == nil {
			return nil
		}
		if !IsTransientRenameError(err) || attempt == renameMaxAttempts-1 {
			return err
		}
		sleep(backoff)
		backoff = nextRenameBackoff(backoff)
	}
	return err
}

func nextRenameBackoff(backoff time.Duration) time.Duration {
	if backoff > renameMaxBackoff/2 {
		return renameMaxBackoff
	}
	return backoff * 2
}

// IsTransientRenameError reports whether err is a transient file-lock or
// permission failure that a short retry may resolve. os.ErrPermission covers
// ERROR_ACCESS_DENIED and POSIX EACCES/EPERM; platforms add their own sharing
// violations where needed.
func IsTransientRenameError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrPermission) || isTransientRenamePlatformError(err)
}
