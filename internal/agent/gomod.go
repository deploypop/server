package agent

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/deploypop/server/internal/build"
)

// Only a dedicated, operator-seeded public module mirror is read. Never mount
// the host module cache or disclose a private module name to a public proxy.
// The sandboxed Go tool verifies .zip and .mod bytes against the project's go.sum.
var modulePath = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*)*$`)
var moduleVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+([+.-][a-zA-Z0-9.-]+)?$`)

func stageGoModules(root, src, deps string, res *build.Result) error {
	f, err := os.Open(filepath.Join(src, "go.sum"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	mirror, err := os.OpenRoot(filepath.Join(root, "go-proxy"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer mirror.Close()
	seen := map[string]bool{}
	budget := int64(256 << 20)
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) != 3 || !modulePath.MatchString(fields[0]) || !moduleVersion.MatchString(fields[1]) {
			continue
		}
		prefix := fields[0] + "/@v/" + fields[1]
		if seen[prefix] {
			continue
		}
		if len(seen) >= 1000 {
			return failure
		}
		seen[prefix] = true
		for _, ext := range []string{".info", ".mod", ".zip"} {
			name := prefix + ext
			file, err := mirror.Open(name)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			size, err := copyModule(file, filepath.Join(deps, name), budget)
			file.Close()
			if err != nil {
				return err
			}
			budget -= size
			if ext == ".zip" {
				res.Hits++
			}
		}
	}
	return scan.Err()
}

func copyModule(src *os.File, dest string, budget int64) (int64, error) {
	st, err := src.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > budget {
		return 0, failure
	}
	if err = os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return 0, err
	}
	n, err := io.CopyN(f, src, st.Size())
	if f.Close() != nil || err != nil {
		return 0, failure
	}
	return n, nil
}
