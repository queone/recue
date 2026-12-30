// Package watch keeps the original tool evidence separate from later filesystem state.
package watch

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"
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

// fileChange is one file of a Codex patch: a change of a patch_apply_end event or of a FileChange item.
type fileChange struct {
	Type    string
	Content *string
	Diff    string `json:"unified_diff"`
	Move    string `json:"move_path"`
}

// text gives the file's text after the change from its text before, or nil when it cannot be rebuilt. A move
// or a delete gives nil.
func (c fileChange) text(base *string) *string {
	switch c.Type {
	case "add":
		return c.Content
	case "update":
		if c.Move != "" {
			return nil
		}
		lines := strings.Split(strings.TrimSuffix(c.Diff, "\n"), "\n")
		if len(lines) >= 2 && strings.HasPrefix(lines[0], "--- ") && strings.HasPrefix(lines[1], "+++ ") {
			lines = lines[2:]
		}
		if result, err := (patchFile{operation: "Update", body: lines}).reconstruct(base); err == nil {
			return &result
		}
	}
	return nil
}

// codexPatch reads a completed Codex patch from an event line: a successful patch_apply_end event, or a
// completed FileChange item. ok is false for any other line.
func codexPatch(line []byte) (call, turn string, changes map[string]fileChange, ok bool) {
	var event struct {
		Payload struct {
			Type    string
			Call    string `json:"call_id"`
			Turn    string `json:"turn_id"`
			Success bool
			Changes map[string]fileChange
			Item    struct {
				Type, ID, Status string
				Changes          map[string]fileChange
			}
		}
	}
	if json.Unmarshal(line, &event) != nil {
		return "", "", nil, false
	}
	p := event.Payload
	switch {
	case p.Type == "patch_apply_end" && p.Success && p.Call != "":
		return p.Call, p.Turn, p.Changes, true
	case p.Type == "item_completed" && p.Item.Type == "FileChange" && p.Item.Status == "completed" && p.Item.ID != "":
		return p.Item.ID, p.Turn, p.Item.Changes, true
	}
	return "", "", nil, false
}

// patchResult uses the client's completed patch event. A shell command, a
// proposed patch or the current contents of a file cannot prove an earlier write.
func (s *session) patchResult(line []byte, cwd, turn, writer, id string, at time.Time) []Version {
	call, patchTurn, changes, ok := codexPatch(line)
	if !ok || patchTurn != "" && patchTurn != turn {
		return nil
	}
	var versions []Version
	for file, change := range changes {
		rel, ok := planPath(s.root, cwd, file, writer, s.scope)
		if !ok {
			continue
		}
		base := s.text[rel]
		delete(s.text, rel)
		value := change.text(base)
		if value == nil || len(*value) > MaxACBytes {
			continue
		}
		s.text[rel] = value
		repo, _ := acRepo(rel)
		s.writeOrder++
		versions = append(versions, Version{ToolID: call, Order: s.writeOrder, AC: rel, Repo: repo, Writer: writer, Session: id, Time: at, Text: *value, Rebuilt: true})
	}
	return versions
}
