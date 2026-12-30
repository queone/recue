// Package embed turns texts into embeddings, lists of numbers that stand for their meaning, with a local
// model that a pinned llama.cpp build runs on the Mac's GPU. No text leaves the Mac.
package embed

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"
	"time"
)

// WorkerCommand is the hidden recue command that runs the embedding child.
const WorkerCommand = "embed-worker"

// Info names the runtime, model and model revision that made a set of vectors. Vectors from different
// Info values cannot be compared.
type Info struct {
	Package  string `json:"package"`
	Model    string `json:"model"`
	Revision string `json:"revision"`
}

// Embedder makes one or more vectors per text: one for each window of a text longer than the model takes.
type Embedder interface {
	Embed(texts []string) (Info, [][][]float32, error)
}

// Proc runs the embedding child, a recue process, or $RECUE_TEST_EMBED for tests. A Timeout above zero
// kills a child that runs longer.
type Proc struct{ Timeout time.Duration }

// FromEnv returns the embedder. Setup problems surface on the first call, with the fix.
func FromEnv() (Embedder, error) { return Proc{}, nil }

// Embed runs the child once with texts and returns its info and each text's vectors, each scaled to
// length 1.
func (p Proc) Embed(texts []string) (Info, [][][]float32, error) {
	info, _, vecs, err := p.embed(texts)
	return info, vecs, err
}

// childEnv drops ggml settings that could make the library load other files.
func childEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "GGML_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func (p Proc) embed(texts []string) (Info, string, [][][]float32, error) {
	ctx := context.Background()
	if p.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.Timeout)
		defer cancel()
	}
	var cmd *exec.Cmd
	if test := os.Getenv("RECUE_TEST_EMBED"); test != "" {
		pins, err := ActivePins()
		if err != nil {
			return Info{}, "", nil, err
		}
		cmd = exec.CommandContext(ctx, test, pins.Info.Model)
	} else {
		exe, err := os.Executable()
		if err != nil {
			return Info{}, "", nil, err
		}
		cmd = exec.CommandContext(ctx, exe, WorkerCommand)
	}
	cmd.Env = childEnv(os.Environ())
	var in bytes.Buffer
	for _, t := range texts {
		b, _ := json.Marshal(map[string]string{"text": t})
		in.Write(append(b, '\n'))
	}
	cmd.WaitDelay = time.Second
	cmd.Stdin = &in
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return Info{}, "", nil, fmt.Errorf("the embedder failed: %v%s", err, tail(stderr.String()))
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	var line infoLine
	if !sc.Scan() || json.Unmarshal(sc.Bytes(), &line) != nil || line.Model == "" {
		return Info{}, "", nil, fmt.Errorf("the embedder printed no info line%s", tail(stderr.String()))
	}
	vecs := make([][][]float32, 0, len(texts))
	for sc.Scan() {
		var ws [][]float32
		if err := json.Unmarshal(sc.Bytes(), &ws); err != nil || len(ws) == 0 || len(ws[0]) == 0 {
			return Info{}, "", nil, fmt.Errorf("the embedder printed a line that is no list of vectors")
		}
		for i := range ws {
			ws[i] = Normalize(ws[i])
		}
		vecs = append(vecs, ws)
	}
	if len(vecs) != len(texts) {
		return Info{}, "", nil, fmt.Errorf("the embedder gave %d vectors for %d texts%s", len(vecs), len(texts),
			tail(stderr.String()))
	}
	return line.Info, line.Device, vecs, nil
}

// Normalize scales v to length 1, so a dot product is the cosine similarity.
func Normalize(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return v
	}
	n := float32(1 / math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * n
	}
	return out
}

// Cosine returns the cosine similarity of two vectors of length 1.
func Cosine(a, b []float32) float32 {
	if len(a) != len(b) {
		return 0
	}
	var s float32
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

func tail(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[len(s)-300:]
	}
	if s == "" {
		return ""
	}
	return "; its stderr ends: " + s
}
