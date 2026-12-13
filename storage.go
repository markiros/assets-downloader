package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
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
func openChild(parent *os.Root, name string, create bool) (*os.Root, error) {
	if create {
		if err := parent.Mkdir(name, 0755); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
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

func (dir storageRoot) openSection(create bool) (*os.Root, error) {
	root := dir.anchor
	for component := range strings.SplitSeq(dir.relative, "/") {
		if component == "." {
			continue
		}
		next, err := openChild(root, component, create)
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

func (dir storageRoot) openCopy(name string) (*os.File, os.FileInfo, error) {
	root, err := dir.openSection(false)
	if err != nil {
		return nil, nil, err
	}
	if root != dir.anchor {
		defer root.Close()
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	entry, err := root.Lstat(name)
	if err != nil || !entry.Mode().IsRegular() || !os.SameFile(info, entry) {
		f.Close()
		return nil, nil, errors.New("resource copy changed or is not a regular file")
	}
	return f, info, nil
}

type stagedCopy struct {
	root      *os.Root
	file      *os.File
	name      string
	closeRoot bool
}

func newStagedCopy(root *os.Root) (stagedCopy, error) {
	name := ".download-" + rand.Text()
	file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0644)
	return stagedCopy{root: root, file: file, name: name}, err
}

func (dir storageRoot) stageCopy() (stagedCopy, error) {
	root, err := dir.openSection(false)
	if errors.Is(err, os.ErrNotExist) {
		// Defer creating the section until there is a validated resource.
		root, err = dir.anchor, nil
	}
	if err != nil {
		return stagedCopy{}, err
	}
	stage, err := newStagedCopy(root)
	stage.closeRoot = root != dir.anchor
	if err != nil && stage.closeRoot {
		root.Close()
	}
	return stage, err
}

func (stage *stagedCopy) discard() {
	if stage.file != nil {
		stage.file.Close()
	}
	stage.root.Remove(stage.name)
	if stage.closeRoot {
		stage.root.Close()
	}
}

func (dir storageRoot) publishCopy(ctx context.Context, stage *stagedCopy, name string, size int64, modified time.Time) error {
	if stage.root != dir.anchor || dir.relative == "." {
		return stage.publish(ctx, name, modified)
	}
	root, err := dir.openSection(true)
	if err != nil {
		return err
	}
	defer root.Close()
	// Link within the section even if it now resides on a different filesystem.
	local, err := newStagedCopy(root)
	if err != nil {
		return err
	}
	defer local.discard()
	if _, err := io.CopyN(local.file, downloadReader{ctx, io.NewSectionReader(stage.file, 0, size)}, size); err != nil {
		return err
	}
	return local.publish(ctx, name, modified)
}

func (stage *stagedCopy) publish(ctx context.Context, name string, modified time.Time) error {
	if !modified.IsZero() {
		if err := setFileModificationTime(stage.file, modified); err != nil {
			return err
		}
	}
	err := stage.file.Close()
	stage.file = nil
	if err != nil {
		return err
	}
	if err := stage.root.MkdirAll(path.Dir(name), 0755); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err = stage.root.Link(stage.name, name)
	if errors.Is(err, os.ErrExist) {
		if info, statErr := stage.root.Lstat(name); statErr == nil && info.Mode().IsRegular() {
			return nil
		}
	}
	return err
}
