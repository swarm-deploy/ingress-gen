package nginx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	stateDirectory = ".ingress-gen"
	revisionPrefix = "revision-"
	configName     = "nginx.generated.conf"
)

var revisionName = regexp.MustCompile(`^revision-[0-9]+$`)

type volume struct {
	path  string
	state string
}

func openVolume(path string) (volume, error) {
	v := volume{path: path, state: filepath.Join(path, stateDirectory)}
	if err := os.Mkdir(v.state, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return v, fmt.Errorf("create revision state directory: %w", err)
	}
	info, err := os.Lstat(v.state)
	if err != nil {
		return v, fmt.Errorf("inspect revision state directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return v, errors.New("revision state must be a private directory")
	}
	return v, nil
}

func (v volume) lock(ctx context.Context) (func(), error) {
	lock, err := os.OpenFile(filepath.Join(v.state, "lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, fmt.Errorf("open revision lock: %w", err)
	}
	for ctx.Err() == nil {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = lock.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = lock.Close()
			return nil, fmt.Errorf("lock revision volume: %w", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(waitInterval):
		}
	}
	_ = lock.Close()
	return nil, fmt.Errorf("lock revision volume: %w", ctx.Err())
}

func (v volume) stage(files map[string][]byte) (string, error) {
	dir, err := os.MkdirTemp(v.state, revisionPrefix)
	if err != nil {
		return "", fmt.Errorf("create revision directory: %w", err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0600); err != nil {
			return "", errors.Join(fmt.Errorf("write revision file %q: %w", name, err), os.RemoveAll(dir))
		}
	}
	return filepath.Base(dir), nil
}

func (v volume) links() (confirmed, active string, err error) {
	confirmed, err = readRevisionLink(filepath.Join(v.state, "confirmed"), "")
	if err != nil {
		return "", "", err
	}
	active, err = readRevisionLink(filepath.Join(v.path, "current"), stateDirectory+"/")
	if err != nil {
		return "", "", err
	}
	for _, name := range []string{confirmed, active} {
		if name == "" {
			continue
		}
		info, err := os.Lstat(filepath.Join(v.state, name))
		if err != nil || !info.IsDir() {
			return "", "", fmt.Errorf("revision %s is missing or is not a directory", name)
		}
	}
	return confirmed, active, nil
}

func readRevisionLink(path, prefix string) (string, error) {
	target, err := os.Readlink(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s revision link: %w", filepath.Base(path), err)
	}
	name, ok := strings.CutPrefix(target, prefix)
	if !ok || !revisionName.MatchString(name) {
		return "", fmt.Errorf("%s points outside owned revisions", filepath.Base(path))
	}
	return name, nil
}

func (v volume) activate(name string) error {
	path := filepath.Join(v.path, "current")
	if name == "" {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return v.replaceLink(path, stateDirectory+"/"+name)
}

func (v volume) confirm(name string) error {
	return v.replaceLink(filepath.Join(v.state, "confirmed"), name)
}

func (v volume) replaceLink(path, target string) error {
	// The lock serializes this staging name across jobs. Both paths are on one volume.
	temp := filepath.Join(v.state, "pending-link")
	if err := os.Remove(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Symlink(target, temp); err != nil {
		return err
	}
	defer func() { _ = os.Remove(temp) }()
	return os.Rename(temp, path)
}

func (v volume) prune(keep ...string) error {
	entries, err := os.ReadDir(v.state)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !revisionName.MatchString(entry.Name()) {
			continue
		}
		retain := false
		for _, name := range keep {
			retain = retain || entry.Name() == name
		}
		if !retain {
			if err := os.RemoveAll(filepath.Join(v.state, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}
