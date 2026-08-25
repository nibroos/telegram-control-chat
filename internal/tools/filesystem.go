package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"telegram-pc-ai/internal/protocol"
)

// DirEntry is one row of list_directory.
type DirEntry struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
	Mode     string `json:"mode"`
}

// ListDirectoryResult is the payload of list_directory.
type ListDirectoryResult struct {
	Path      string     `json:"path"`
	Entries   []DirEntry `json:"entries"`
	Total     int        `json:"total"`
	Truncated bool       `json:"truncated,omitempty"`
}

func (e *Executor) listDirectory(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		Path string `json:"path"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	resolved, pathErr := e.paths.Resolve(a.Path, true)
	if pathErr != nil {
		return nil, nil, pathErr
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrFileNotFound, "cannot stat %s", a.Path)
	}
	if !info.IsDir() {
		return nil, nil, protocol.Errorf(protocol.ErrInvalidArgument, "%s is not a directory", a.Path)
	}

	entries, err := os.ReadDir(resolved)
	if err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot read directory: %v", err)
	}
	out := make([]DirEntry, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		kind := "file"
		switch {
		case entry.IsDir():
			kind = "directory"
		case info.Mode()&os.ModeSymlink != 0:
			kind = "symlink"
		case info.Mode()&os.ModeNamedPipe != 0:
			kind = "pipe"
		case info.Mode()&os.ModeSocket != 0:
			kind = "socket"
		}
		out = append(out, DirEntry{
			Name:     entry.Name(),
			Type:     kind,
			Size:     info.Size(),
			Modified: info.ModTime().Format(time.RFC3339),
			Mode:     info.Mode().Perm().String(),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].Type == "directory") != (out[j].Type == "directory") {
			return out[i].Type == "directory"
		}
		return out[i].Name < out[j].Name
	})

	total := len(out)
	truncated := false
	if len(out) > e.limits.MaxDirEntries {
		out = out[:e.limits.MaxDirEntries]
		truncated = true
	}
	return &ListDirectoryResult{Path: resolved, Entries: out, Total: total, Truncated: truncated}, nil, nil
}

// ReadFileResult is the payload of read_file.
type ReadFileResult struct {
	Success   bool   `json:"success"`
	Path      string `json:"path"`
	Content   string `json:"content"`
	Bytes     int64  `json:"bytes"`
	Lines     int    `json:"lines,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Note      string `json:"note,omitempty"`
}

func (e *Executor) readFile(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		Path      string `json:"path"`
		MaxBytes  int64  `json:"max_bytes"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	resolved, pathErr := e.paths.Resolve(a.Path, true)
	if pathErr != nil {
		return nil, nil, pathErr
	}

	f, openErr := openNoFollow(resolved, os.O_RDONLY, 0)
	if openErr != nil {
		return nil, nil, openErr
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot stat file: %v", err)
	}
	if info.IsDir() {
		return nil, nil, protocol.Errorf(protocol.ErrInvalidArgument, "%s is a directory; use list_directory", a.Path)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, protocol.Errorf(protocol.ErrInvalidArgument, "%s is not a regular file", a.Path)
	}

	limit := e.limits.MaxFileBytes
	if a.MaxBytes > 0 && a.MaxBytes < limit {
		limit = a.MaxBytes
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot read file: %v", err)
	}
	truncated := int64(len(data)) > limit
	if truncated {
		data = data[:limit]
	}
	// A binary blob would be meaningless to the model and expensive to send.
	if !utf8.Valid(data) || bytesContainNUL(data) {
		return nil, nil, protocol.Errorf(protocol.ErrInvalidArgument,
			"%s is not UTF-8 text (%d bytes) and was not read", a.Path, info.Size())
	}

	content := string(data)
	lineCount := strings.Count(content, "\n")
	if len(content) > 0 && !strings.HasSuffix(content, "\n") {
		lineCount++
	}
	note := ""
	if a.StartLine > 0 || a.EndLine > 0 {
		content, note = sliceLines(content, a.StartLine, a.EndLine)
	}
	if truncated {
		note = strings.TrimSpace(note + fmt.Sprintf(" Output truncated at %d bytes of %d.", limit, info.Size()))
	}
	return &ReadFileResult{
		Success: true, Path: resolved, Content: content, Bytes: info.Size(),
		Lines: lineCount, Truncated: truncated, Note: note,
	}, nil, nil
}

// WriteFileResult is the payload of write_file.
type WriteFileResult struct {
	Success      bool   `json:"success"`
	Path         string `json:"path"`
	BytesWritten int    `json:"bytes_written"`
	Created      bool   `json:"created"`
	PreviousSize int64  `json:"previous_size,omitempty"`
}

func (e *Executor) writeFile(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	if int64(len(a.Content)) > e.limits.MaxFileBytes {
		return nil, nil, protocol.Errorf(protocol.ErrInvalidArgument,
			"content is %d bytes, which exceeds the %d byte limit", len(a.Content), e.limits.MaxFileBytes)
	}
	resolved, pathErr := e.paths.Resolve(a.Path, false)
	if pathErr != nil {
		return nil, nil, pathErr
	}
	parent := filepath.Dir(resolved)
	parentInfo, err := os.Stat(parent)
	if err != nil || !parentInfo.IsDir() {
		// Directories are not created implicitly: a typo in a path should fail
		// loudly rather than scatter new directories across the machine.
		return nil, nil, protocol.Errorf(protocol.ErrFileNotFound,
			"parent directory %s does not exist", parent)
	}

	created := true
	var previousSize int64
	if info, err := os.Lstat(resolved); err == nil {
		if !info.Mode().IsRegular() {
			return nil, nil, protocol.Errorf(protocol.ErrPermissionDenied,
				"%s exists and is not a regular file", a.Path)
		}
		created = false
		previousSize = info.Size()
	}

	// Write to a sibling temporary file and rename, so a failure part-way
	// through cannot leave the original truncated.
	tmp, err := os.CreateTemp(parent, ".tpca-*")
	if err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot create temporary file: %v", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.WriteString(a.Content); err != nil {
		tmp.Close()
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot write file: %v", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot flush file: %v", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot close file: %v", err)
	}
	mode := os.FileMode(0o644)
	if !created {
		if info, err := os.Stat(resolved); err == nil {
			mode = info.Mode().Perm()
		}
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot set file mode: %v", err)
	}
	if err := os.Rename(tmpName, resolved); err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot replace file: %v", err)
	}
	return &WriteFileResult{
		Success: true, Path: resolved, BytesWritten: len(a.Content),
		Created: created, PreviousSize: previousSize,
	}, nil, nil
}

// DeleteFileResult is the payload of delete_file.
type DeleteFileResult struct {
	Success bool   `json:"success"`
	Path    string `json:"path"`
	Kind    string `json:"kind"`
	Entries int    `json:"entries_removed,omitempty"`
}

func (e *Executor) deleteFile(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		Path      string `json:"path"`
		Recursive bool   `json:"recursive"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	resolved, pathErr := e.paths.Resolve(a.Path, true)
	if pathErr != nil {
		return nil, nil, pathErr
	}
	// Deleting an allowed root itself would remove the sandbox.
	for _, root := range e.paths.AllowedRoots() {
		if filepath.Clean(root) == resolved {
			return nil, nil, protocol.Errorf(protocol.ErrPermissionDenied,
				"refusing to delete the allowed root directory %s", resolved)
		}
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrFileNotFound, "cannot stat %s", a.Path)
	}
	if info.IsDir() {
		if !a.Recursive {
			return nil, nil, protocol.Errorf(protocol.ErrInvalidArgument,
				"%s is a directory; pass recursive=true to delete it and its contents", a.Path)
		}
		count := countEntries(resolved)
		if err := os.RemoveAll(resolved); err != nil {
			return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot delete directory: %v", err)
		}
		return &DeleteFileResult{Success: true, Path: resolved, Kind: "directory", Entries: count}, nil, nil
	}
	if err := os.Remove(resolved); err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot delete file: %v", err)
	}
	return &DeleteFileResult{Success: true, Path: resolved, Kind: "file"}, nil, nil
}

// MoveFileResult is the payload of move_file.
type MoveFileResult struct {
	Success     bool   `json:"success"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
}

func (e *Executor) moveFile(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		Source      string `json:"source"`
		Destination string `json:"destination"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	// Both ends are validated: moving a file *out* of the sandbox would be as
	// much of an escape as reading one from outside it.
	src, pathErr := e.paths.Resolve(a.Source, true)
	if pathErr != nil {
		return nil, nil, pathErr
	}
	dst, pathErr := e.paths.Resolve(a.Destination, false)
	if pathErr != nil {
		return nil, nil, pathErr
	}
	if src == dst {
		return nil, nil, protocol.Errorf(protocol.ErrInvalidArgument, "source and destination are the same path")
	}
	parentInfo, err := os.Stat(filepath.Dir(dst))
	if err != nil || !parentInfo.IsDir() {
		return nil, nil, protocol.Errorf(protocol.ErrFileNotFound,
			"destination directory %s does not exist", filepath.Dir(dst))
	}
	// If the destination names an existing directory, move into it, matching
	// the behaviour a user expects from mv.
	if info, err := os.Stat(dst); err == nil && info.IsDir() {
		dst = filepath.Join(dst, filepath.Base(src))
		if _, pathErr := e.paths.Resolve(dst, false); pathErr != nil {
			return nil, nil, pathErr
		}
	}
	if _, err := os.Lstat(dst); err == nil {
		return nil, nil, protocol.Errorf(protocol.ErrInvalidArgument,
			"destination %s already exists", dst)
	}
	if err := os.Rename(src, dst); err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot move: %v", err)
	}
	return &MoveFileResult{Success: true, Source: src, Destination: dst}, nil, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// openNoFollow opens a path refusing to traverse a final symlink. The path has
// already been resolved and checked; O_NOFOLLOW closes the window in which a
// symlink could be swapped in between the check and the open.
func openNoFollow(path string, flag int, perm os.FileMode) (*os.File, *protocol.Error) {
	f, err := os.OpenFile(path, flag|syscall.O_NOFOLLOW, perm)
	if err == nil {
		return f, nil
	}
	switch {
	case os.IsNotExist(err):
		return nil, protocol.Errorf(protocol.ErrFileNotFound, "no such file: %s", path)
	case os.IsPermission(err):
		return nil, protocol.Errorf(protocol.ErrPermissionDenied, "the operating system denied access to %s", path)
	case strings.Contains(err.Error(), "too many levels of symbolic links"):
		return nil, protocol.Errorf(protocol.ErrPermissionDenied, "%s is a symbolic link", path)
	default:
		return nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot open %s: %v", path, err)
	}
}

func bytesContainNUL(b []byte) bool {
	for _, c := range b {
		if c == 0 {
			return true
		}
	}
	return false
}

func sliceLines(content string, start, end int) (string, string) {
	lines := strings.Split(content, "\n")
	if start <= 0 {
		start = 1
	}
	if end <= 0 || end > len(lines) {
		end = len(lines)
	}
	if start > len(lines) {
		return "", fmt.Sprintf("start_line %d is past the end of the file (%d lines).", start, len(lines))
	}
	if start > end {
		return "", fmt.Sprintf("start_line %d is after end_line %d.", start, end)
	}
	return strings.Join(lines[start-1:end], "\n"), fmt.Sprintf("Showing lines %d-%d of %d.", start, end, len(lines))
}

func countEntries(root string) int {
	count := 0
	_ = filepath.WalkDir(root, func(string, os.DirEntry, error) error {
		count++
		return nil
	})
	return count
}
