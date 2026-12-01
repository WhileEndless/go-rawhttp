package buffer

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// Permit unlinking the temp file while an independent reader still owns it.
func openSpillReader(path string) (*os.File, error) {
	name, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(name, `\\?\`) && !strings.HasPrefix(name, `\\.\`) {
		if hostPath, unc := strings.CutPrefix(name, `\\`); unc {
			name = `\\?\UNC\` + hostPath
		} else {
			name = `\\?\` + name
		}
	}
	ptr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(ptr, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}
