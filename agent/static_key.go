package bee

import (
	"errors"
	"io"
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
	opened, err := openRegularNoFollow(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", fail(code, path+" does not exist")
	case err != nil:
		return "", fail(code, path+" is not a readable regular file")
	}
	defer opened.Close()
	if err := validatePrivateFile(opened); err != nil {
		return "", fail(code, path+" must be a private file owned by this user")
	}
	info, err := opened.Stat()
	if err != nil || info.Size() > 1024 {
		return "", fail(code, path+" is too large for a key")
	}
	raw, err := io.ReadAll(io.LimitReader(opened, 1025))
	if err != nil || len(raw) > 1024 {
		return "", fail(code, path+" is too large for a key")
	}
	key := strings.TrimSpace(string(raw))
	if key == "" || strings.IndexFunc(key, unicode.IsSpace) >= 0 || (tee.Secret{Header: "authorization", Scheme: "Bearer", Token: key}).Validate() != nil {
		// The key is never echoed.
		return "", fail(code, path+" does not hold a single key")
	}
	return key, nil
}
