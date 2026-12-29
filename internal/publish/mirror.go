package publish

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// WithSourceMirror must run before serving. The operator provisions independent
// storage and seeds any existing objects before enabling the second path.
func (s *Service) WithSourceMirror(dir string) error {
	first, err := os.Lstat(s.root)
	if err != nil {
		return err
	}
	second, err := os.Lstat(dir)
	if err != nil || !filepath.IsAbs(dir) || !second.IsDir() || second.Mode().Perm()&0077 != 0 || os.SameFile(first, second) || s.mirror != "" {
		return errors.New("distinct private source mirror required")
	}
	s.mirror = dir
	s.sourceIDs = map[string]os.FileInfo{s.root: first, dir: second}
	return nil
}

func (s *Service) stores() []string {
	if s.mirror == "" {
		return []string{s.root}
	}
	return []string{s.root, s.mirror}
}

func (s *Service) current(dir string) bool {
	if s.mirror == "" {
		return true
	}
	info, err := os.Lstat(dir)
	return err == nil && info.Mode().Perm()&0077 == 0 && os.SameFile(info, s.sourceIDs[dir])
}

func (s *Service) replicate(c claim) error {
	if s.mirror == "" {
		return nil
	}
	if !s.current(s.root) || !s.current(s.mirror) {
		return ErrConflict
	}
	src, err := os.Open(filepath.Join(s.root, c.name))
	if err != nil {
		return err
	}
	defer src.Close()
	path := filepath.Join(s.mirror, c.name)
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = copyChecked(dst, src, c); err == nil {
		err = dst.Sync()
	}
	if err = errors.Join(err, dst.Close()); err != nil {
		return err
	}
	d, err := os.Open(s.mirror)
	if err != nil {
		return err
	}
	defer d.Close()
	if err = d.Sync(); err != nil {
		return err
	}
	if !s.current(s.root) || !s.current(s.mirror) {
		return ErrConflict
	}
	return nil
}

// Only read after checking the current lease. Never emit a partial object and
// then retry on another replica.
func (s *Service) source(ref, expected string) ([]byte, error) {
	if !objectName.MatchString(ref) || !validDigest.MatchString(expected) {
		return nil, ErrContent
	}
	for _, dir := range s.stores() {
		if !s.current(dir) {
			continue
		}
		path := filepath.Join(dir, ref)
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() || st.Size() > MaxZIP {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(f, MaxZIP+1))
		f.Close()
		sum := sha256.Sum256(data)
		if err == nil && len(data) <= MaxZIP && hex.EncodeToString(sum[:]) == expected {
			return data, nil
		}
	}
	return nil, ErrContent
}
