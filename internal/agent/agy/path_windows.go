package agy

import (
	"path/filepath"
	"strings"
)

func hasDataDirSuffix(path string) bool {
	cleaned := filepath.Clean(path)
	return strings.EqualFold(filepath.Base(cleaned), DataDirName) &&
		strings.EqualFold(filepath.Dir(cleaned), filepath.Join(filepath.Dir(filepath.Dir(cleaned)), ParentDirName)) &&
		strings.EqualFold(filepath.Base(filepath.Dir(cleaned)), ParentDirName)
}
