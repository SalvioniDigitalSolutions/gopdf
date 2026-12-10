//go:build !windows

package vision

import (
	"fmt"
	"os"
	"syscall"
)

func verifyFileOwner(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return fmt.Errorf("vision: unable to verify owner of %q", info.Name())
	}
	want := uint32(os.Getuid())
	if st.Uid != want {
		return fmt.Errorf("vision: %q owned by uid %d, want %d", info.Name(), st.Uid, want)
	}
	return nil
}
