package watch

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"strings"
	"time"
)

// conversation pairs visible messages along transcript ancestry. The verified user
// entries establish which Codex inputs before turn_context belong to this folder.
func conversation(path, client, repo, id, root string, scope Scope, end int64, digest string, since time.Time, users []Entry) ([]Entry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	reader := bufio.NewReader(io.TeeReader(io.LimitReader(f, end), h))
	type pair struct{ user, reply string }
	var previous pair
	branches := map[string]pair{}
	inputs := map[int64][]int{}
	for i, e := range users {
		inputs[e.Time.UnixNano()] = append(inputs[e.Time.UnixNano()], i)
	}
	var result []Entry
	var turn, cwd string
	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		r, err := parseRecord(line)
		if err != nil {
			return nil, err
		}
		if client == "codex" {
			if next, ok := turnMarker(r, line); ok && next != turn {
				turn = next
				cwd = ""
				previous.user = ""
			}
			if r.Type == "turn_context" {
				cwd = codexTurnCwd(line)
				scope = scope.withLine(root, id, cwd, line)
				if scope.RepoOf(root, cwd) != repo {
					previous = pair{}
				}
			}
		}
		if !r.read && client == "claude" && r.UUID != "" {
			// An attachment or system record between a prompt and its reply passes the prompt on. A message
			// from another session is a meta user record, so it passes nothing.
			if state, ok := branches[r.ParentUUID]; ok {
				branches[r.UUID] = state
			}
		}
		if !r.read || r.IsSidechain || r.IsMeta || r.IsCompactSummary {
			continue
		}
		state := previous
		if client == "claude" {
			scope = scope.withLine(root, id, r.Cwd, line)
			if r.SessionID != id || scope.RepoOf(root, r.Cwd) != repo {
				previous = pair{}
				continue
			}
			if r.UUID != "" {
				state = branches[r.ParentUUID]
			}
		}
		var user string
		if r.Type == "user" {
			user = userText(r)
		}
		if client == "codex" {
			user = codexUserText(r)
		}
		if cleaned := cleanGoal(user); cleaned != "" {
			for _, i := range inputs[r.Timestamp.UnixNano()] {
				if users[i].Hash == textHash(cleaned) {
					users[i].Context = state.reply
					if scope.lineKey != "" && (client == "claude" || cwd != "") {
						users[i].SourceRecord = scope.lineKey
					}
					state.user = cleaned
					state.reply = ""
				}
			}
		}
		assistant := r.Type == "assistant" || r.Payload != nil && r.Payload.Role == "assistant" && r.Payload.Type == "message" && scope.RepoOf(root, cwd) == repo
		if assistant {
			var words []string
			for _, b := range r.blocks {
				if b.Type == "text" || b.Type == "output_text" {
					words = append(words, b.Text)
				}
			}
			reply := strings.TrimSpace(strings.Join(words, "\n"))
			if reply != "" && !strings.Contains(reply, PrivateOrigin) && !r.Timestamp.Before(since) {
				for _, e := range messageEntries(repo, id, reply, cut(state.user, MaxACBytes), r.Timestamp) {
					e.SourceRecord = scope.lineKey
					e.Kind = KindAgent
					e.ID = entryID(KindAgent, e.ID)
					e.Turn = turn
					e.Final = r.Message != nil && r.Message.StopReason == "end_turn" || r.Payload != nil && r.Payload.Phase == "final_answer"
					result = append(result, e)
				}
				state.reply = cut(reply, maxContext)
			}
		}
		previous = state
		if r.UUID != "" {
			branches[r.UUID] = state
		}
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return nil, errPrefixChanged
	}
	return result, nil
}
