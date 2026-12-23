// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"syscall"
)

// dirPerm and filePerm keep attachments readable only by the account
// running the service. Attachments are tenant mail content, so the
// group and world bits of the usual 0755/0644 grant more than anyone
// needs on a shared host.
const (
	dirPerm  os.FileMode = 0o750
	filePerm os.FileMode = 0o640
)

type fsStore struct {
	// root confines every operation below the base directory. Using
	// os.Root rather than joining paths and checking the prefix means
	// the containment is enforced by the OS on each path element, so
	// it holds against a symlink planted inside the tree as well as
	// against ".." in a key - a prefix check on the resolved string
	// only catches the second.
	root *os.Root
	base string
}

func newFSStore(base string) (*fsStore, error) {
	if base == "" {
		base = "data/attachments"
	}

	if err := os.MkdirAll(base, dirPerm); err != nil {
		return nil, fmt.Errorf("blob fs mkdir %q: %w", base, err)
	}

	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, fmt.Errorf("blob fs open root %q: %w", base, err)
	}

	return &fsStore{root: root, base: base}, nil
}

// rel validates a key as a root-relative slash path.
//
// It REFUSES an escaping key rather than clamping it. Normalizing
// "../escape" to "escape" would silently map two different keys onto
// one file, so a caller with a bug would corrupt data instead of
// getting an error. Keys are server-generated, so this is defense in
// depth on top of os.Root, which refuses the escape regardless.
func (f *fsStore) rel(key string) (string, error) {
	if key == "" {
		return "", fmt.Errorf("blob key is empty")
	}

	if strings.HasPrefix(key, "/") {
		return "", fmt.Errorf("blob key %q must be relative", key)
	}

	if key != path.Clean(key) {
		return "", fmt.Errorf("blob key %q is not in canonical form", key)
	}

	for elem := range strings.SplitSeq(key, "/") {
		if elem == ".." || elem == "." || elem == "" {
			return "", fmt.Errorf("blob key %q escapes the base directory", key)
		}
	}

	return key, nil
}

// Put writes the blob, replacing one already under the key. It is on
// the disk when this returns: the row naming it is committed next, and
// Postgres does not lose a committed row in a power cut, so a file still
// in the page cache would leave a message whose attachment is gone.
func (f *fsStore) Put(_ context.Context, key string, r io.Reader, _ string) error {
	name, err := f.rel(key)
	if err != nil {
		return err
	}

	file, err := f.create(name)
	if os.IsNotExist(err) {
		// A Delete emptied and removed the directory between the mkdir
		// and the create. Once more is enough: the directory is made again.
		file, err = f.create(name)
	}

	if err != nil {
		return err
	}

	_, err = io.Copy(file, r)
	if err == nil {
		err = file.Sync()
	}

	// Checked, not deferred: a close error on a write means the bytes
	// may not have reached the disk, and reporting success there would
	// lose an attachment silently.
	if cerr := file.Close(); err == nil {
		err = cerr
	}

	if err == nil {
		err = f.syncDirs(name)
	}

	if err != nil {
		// No row will name it, so nothing would ever remove it.
		_ = f.root.Remove(name)
		f.pruneDirs(name)

		return fmt.Errorf("blob fs write %q: %w", name, err)
	}

	return nil
}

// syncDirs makes the entries that find name durable: a file's own sync
// covers its bytes and not its name. Every directory above it, since any
// of them may have been made for this file.
func (f *fsStore) syncDirs(name string) error {
	for dir := path.Dir(name); ; dir = path.Dir(dir) {
		if err := f.syncDir(dir); err != nil {
			return err
		}

		if dir == "." {
			return nil
		}
	}
}

func (f *fsStore) syncDir(dir string) error {
	d, err := f.root.Open(dir)
	if err != nil {
		return err
	}

	defer func() { _ = d.Close() }()

	// Some network filesystems have no such operation on a directory,
	// and refusing every attachment there would be the worse outcome.
	err = d.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		return nil
	}

	return err
}

// create makes the blob's directory and opens the file for writing.
func (f *fsStore) create(name string) (*os.File, error) {
	if dir := path.Dir(name); dir != "." {
		if err := f.root.MkdirAll(dir, dirPerm); err != nil {
			return nil, fmt.Errorf("blob fs mkdir %q: %w", dir, err)
		}
	}

	file, err := f.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, filePerm)
	if err != nil {
		return nil, fmt.Errorf("blob fs create %q: %w", name, err)
	}

	return file, nil
}

// Get returns one blob by id, or nil when there is no such row.
func (f *fsStore) Get(_ context.Context, key string) (io.ReadCloser, error) {
	name, err := f.rel(key)
	if err != nil {
		return nil, err
	}

	file, err := f.root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("blob fs open %q: %w", name, err)
	}

	return file, nil
}

// Delete removes one blob by id.
func (f *fsStore) Delete(_ context.Context, key string) error {
	name, err := f.rel(key)
	if err != nil {
		return err
	}

	if err := f.root.Remove(name); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("blob fs delete %q: %w", name, err)
	}

	f.pruneDirs(name)

	return nil
}

// pruneDirs removes the directories above name that the delete left
// empty, so a message whose files are gone leaves no directory behind.
// It stops at the first one that is not empty, and never removes the
// top-level prefix (inbound, emails, ...), which every Put shares.
// Removing a directory only succeeds when it is empty, so a sibling
// written meanwhile keeps it.
func (f *fsStore) pruneDirs(name string) {
	for dir := path.Dir(name); strings.Contains(dir, "/"); dir = path.Dir(dir) {
		if err := f.root.Remove(dir); err != nil {
			return
		}
	}
}
