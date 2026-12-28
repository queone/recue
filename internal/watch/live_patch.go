// Package watch keeps the original tool evidence separate from later filesystem state.
package watch

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
)

var errUnknownPatch = errors.New("patch has no unique known base")

// A patch is usable only when every operation on this path has a single interpretation.
// Unsupported updates invalidate the old version, so a later stop cannot judge stale text.
type patchFile struct {
	name, operation string
	body            []string
}

func splitPatch(command string) ([]patchFile, error) {
	lines := strings.Split(strings.TrimSuffix(command, "\n"), "\n")
	if len(lines) < 3 || lines[0] != "*** Begin Patch" || lines[len(lines)-1] != "*** End Patch" {
		return nil, errUnknownPatch
	}
	var files []patchFile
	for _, line := range lines[1 : len(lines)-1] {
		if strings.HasPrefix(line, "*** ") && line != "*** End of File" {
			op, path, ok := strings.Cut(strings.TrimPrefix(line, "*** "), " File: ")
			if !ok || path == "" || (op != "Add" && op != "Update" && op != "Delete") {
				return nil, errUnknownPatch
			}
			files = append(files, patchFile{name: filepath.Clean(path), operation: op})
		} else if len(files) > 0 {
			files[len(files)-1].body = append(files[len(files)-1].body, line)
		} else {
			return nil, errUnknownPatch
		}
	}
	if len(files) == 0 {
		return nil, errUnknownPatch
	}
	return files, nil
}

func (p patchFile) reconstruct(base *string) (string, error) {
	if p.operation == "Add" {
		var out strings.Builder
		for _, line := range p.body {
			if !strings.HasPrefix(line, "+") {
				return "", errUnknownPatch
			}
			out.WriteString(line[1:])
			out.WriteByte('\n')
		}
		return out.String(), nil
	}
	if p.operation != "Update" || base == nil || !strings.HasSuffix(*base, "\n") {
		return "", errUnknownPatch
	}
	lines := strings.Split(strings.TrimSuffix(*base, "\n"), "\n")
	cursor := 0
	for i := 0; i < len(p.body); {
		if !strings.HasPrefix(p.body[i], "@@") {
			return "", errUnknownPatch
		}
		i++
		var old, newLines []string
		eof := false
		for i < len(p.body) && !strings.HasPrefix(p.body[i], "@@") {
			line := p.body[i]
			i++
			if line == "*** End of File" {
				eof = true
				break
			}
			if line == "" {
				return "", errUnknownPatch
			}
			switch line[0] {
			case ' ':
				old = append(old, line[1:])
				newLines = append(newLines, line[1:])
			case '-':
				old = append(old, line[1:])
			case '+':
				newLines = append(newLines, line[1:])
			default:
				return "", errUnknownPatch
			}
		}
		if len(old) == 0 {
			return "", errUnknownPatch
		}
		at := -1
		for j := cursor; j+len(old) <= len(lines); j++ {
			if slices.Equal(lines[j:j+len(old)], old) && (!eof || j+len(old) == len(lines)) {
				if at >= 0 {
					return "", errUnknownPatch
				}
				at = j
			}
		}
		if at < 0 {
			return "", errUnknownPatch
		}
		lines = slices.Replace(lines, at, at+len(old), newLines...)
		cursor = at + len(newLines)
	}
	if len(lines) == 0 {
		return "", nil
	}
	return strings.Join(lines, "\n") + "\n", nil
}
