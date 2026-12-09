//go:build windows

package vision

import "os"

func verifyFileOwner(os.FileInfo) error {
	return nil
}
