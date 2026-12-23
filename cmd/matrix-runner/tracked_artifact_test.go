package main

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A TinyGo build without -o leaves an executable named after the command at the
// repository root, where it is easy to commit by accident.
func TestRepositoryTracksNoCompiledExecutable(t *testing.T) {
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Skipf("not a git checkout: %v", err)
	}
	root := strings.TrimSpace(string(top))
	list, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}

	magics := [][]byte{
		[]byte("\x7fELF"),
		[]byte("\xcf\xfa\xed\xfe"), // Mach-O, 64-bit
		[]byte("\xce\xfa\xed\xfe"), // Mach-O, 32-bit
		[]byte("MZ\x90\x00"),       // PE
	}
	for _, name := range strings.Split(strings.TrimRight(string(list), "\x00"), "\x00") {
		path := filepath.Join(root, name)
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the working tree
		}
		if err != nil {
			t.Fatalf("lstat %s: %v", name, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		file, err := os.Open(path)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		head := make([]byte, 4)
		n, err := io.ReadFull(file, head)
		_ = file.Close()
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("read %s: %v", name, err)
		}
		for _, magic := range magics {
			if bytes.HasPrefix(head[:n], magic) {
				t.Errorf("tracked file %s is a compiled executable; remove it from the repository", name)
			}
		}
	}
}
