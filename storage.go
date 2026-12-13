package main

import (
	"crypto/rand"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Pin the nearest existing directory so HEAD never needs to create a section.
type storageRoot struct {
	anchor   *os.Root
	relative string
}

func openStorage(dir string) (storageRoot, error) {
	dir = filepath.Clean(dir)
	existing := dir
	for {
		_, err := os.Lstat(existing)
		if !errors.Is(err, os.ErrNotExist) {
			break
		}
		existing = filepath.Dir(existing)
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return storageRoot{}, err
	}
	if resolved == "/" && existing == dir {
		return storageRoot{}, errors.New("resource directory resolves to filesystem root")
	}
	relative, err := filepath.Rel(existing, dir)
	if err != nil {
		return storageRoot{}, err
	}
	anchor, err := os.OpenRoot(resolved)
	return storageRoot{anchor, relative}, err
}

func (cfg Config) close() {
	for _, site := range cfg.Sites {
		for _, root := range site.roots {
			root.anchor.Close()
		}
	}
}

// Open one component at a time. Compare identities after opening so a
// concurrent symlink replacement cannot redirect the next operation.
func openChild(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Mkdir(name, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil {
		child.Close()
		return nil, err
	}
	entry, err := parent.Lstat(name)
	if err != nil || !os.SameFile(opened, entry) {
		child.Close()
		return nil, errors.New("resource directory changed or is a symlink")
	}
	return child, nil
}

func (dir storageRoot) openSection() (*os.Root, error) {
	root := dir.anchor
	for component := range strings.SplitSeq(dir.relative, "/") {
		if component == "." {
			continue
		}
		next, err := openChild(root, component)
		if root != dir.anchor {
			root.Close()
		}
		if err != nil {
			return nil, err
		}
		root = next
	}
	return root, nil
}

func (dir storageRoot) saveCopy(name string, data []byte) error {
	root, err := dir.openSection()
	if err != nil {
		return err
	}
	if root != dir.anchor {
		defer root.Close()
	}
	if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
		return err
	}
	// Stage in the section root and resolve the destination again at publication.

	tmp := ".download-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	err = root.Link(tmp, name)
	if errors.Is(err, os.ErrExist) {
		if info, statErr := root.Lstat(name); statErr == nil && info.Mode().IsRegular() {
			return nil
		}
	}
	return err
}
