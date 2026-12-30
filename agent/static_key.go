package bee

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/tokhive/tee/tee"
)

// readStaticKeyFile is shared by official API and reseller sources. The
// caller supplies its public diagnostic code; key bytes are never echoed.
func readStaticKeyFile(path, code string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fail(code, "key_file must be an absolute path")
	}
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", fail(code, path+" does not exist")
	case err != nil || !info.Mode().IsRegular():
		return "", fail(code, path+" is not a readable regular file")
	case info.Size() > 1024:
		return "", fail(code, path+" is too large for a key")
	}
	// Who may read the file is checked on the open file, as each system
	// keeps it: Unix in its mode, Windows in its owner and DACL.
	file, err := openRegularNoFollow(path)
	if err != nil {
		return "", fail(code, path+" could not be opened as a readable regular file")
	}
	defer file.Close()
	if err := validatePrivateFile(file); err != nil {
		return "", fail(code, err.Error())
	}
	raw, err := io.ReadAll(io.LimitReader(file, 1025))
	if err != nil {
		return "", fail(code, path+" could not be read")
	}
	if len(raw) > 1024 {
		return "", fail(code, path+" is too large for a key")
	}
	key := strings.TrimSpace(string(raw))
	if key == "" || strings.IndexFunc(key, unicode.IsSpace) >= 0 || (tee.Secret{Header: "authorization", Scheme: "Bearer", Token: key}).Validate() != nil {
		// The key is never echoed.
		return "", fail(code, path+" does not hold a single key")
	}
	return key, nil
}
