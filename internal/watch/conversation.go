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
// Claude can save one reply as several records with one message ID; when any of them
// shows a note, no record of that reply is evidence or context, in whatever order they come.
func conversation(path, client, repo, id string, scope Scope, end int64, digest string, since time.Time, users []Entry) ([]Entry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	reader := bufio.NewReader(io.TeeReader(io.LimitReader(f, end), h))
	type pair struct{ user, reply, msg string } // msg is the message ID of the reply, when it has one
	var previous pair
	branches := map[string]pair{}
	inputs := map[int64][]int{}
	for i, e := range users {
		inputs[e.Time.UnixNano()] = append(inputs[e.Time.UnixNano()], i)
	}
	var result []Entry
	var resultMsgs []string         // the message ID of each entry in result
	noteMsgs := map[string]bool{}   // the message IDs of replies that show a note
	contextMsgs := map[int]string{} // the message ID of the reply each user entry took its context from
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
				scope = scope.withLine(id, cwd, line)
				if scope.RepoOf(cwd) != repo {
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
			scope = scope.withLine(id, r.Cwd, line)
			if r.SessionID != id || scope.RepoOf(r.Cwd) != repo {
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
					contextMsgs[i] = state.msg
					if scope.lineKey != "" && (client == "claude" || cwd != "") {
						users[i].SourceRecord = scope.lineKey
					}
					state.user = cleaned
					state.reply, state.msg = "", ""
				}
			}
		}
		assistant := r.Type == "assistant" || r.Payload != nil && r.Payload.Role == "assistant" && r.Payload.Type == "message" && scope.RepoOf(cwd) == repo
		if assistant {
			var words []string
			for _, b := range r.blocks {
				if b.Type == "text" || b.Type == "output_text" {
					words = append(words, b.Text)
				}
			}
			reply := strings.TrimSpace(strings.Join(words, "\n"))
			msg := ""
			if r.Message != nil {
				msg = r.Message.ID
			}
			if msg != "" && holdsNote(reply) {
				noteMsgs[msg] = true
			}
			if reply != "" && !holdsNote(reply) && !r.Timestamp.Before(since) {
				for _, e := range messageEntries(repo, id, reply, cut(state.user, MaxACBytes), r.Timestamp) {
					e.SourceRecord = scope.lineKey
					e.Kind = KindAgent
					e.ID = entryID(KindAgent, e.ID)
					e.Turn = turn
					e.Final = r.Message != nil && r.Message.StopReason == "end_turn" || r.Payload != nil && r.Payload.Phase == "final_answer"
					result = append(result, e)
					resultMsgs = append(resultMsgs, msg)
				}
				state.reply, state.msg = cut(reply, maxContext), msg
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
	for i, msg := range contextMsgs {
		if noteMsgs[msg] {
			users[i].Context = ""
		}
	}
	kept := result[:0]
	for i, e := range result {
		if !noteMsgs[resultMsgs[i]] {
			kept = append(kept, e)
		}
	}
	return kept, nil
}
