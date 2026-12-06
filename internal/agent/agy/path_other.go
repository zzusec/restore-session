//go:build !windows

package agy

import "path/filepath"

func hasDataDirSuffix(path string) bool {
	cleaned := filepath.Clean(path)
	return filepath.Base(cleaned) == DataDirName &&
		filepath.Base(filepath.Dir(cleaned)) == ParentDirName
}
