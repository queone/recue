// Package embed turns texts into embeddings, lists of numbers that stand for their meaning, with a local
// model run by a short Python script. No text leaves the Mac.
package embed

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"
	"time"
)

//go:embed embed.py
var script string

// DefaultModel is the embedding model when $REDE_EMBED_MODEL is unset.
const DefaultModel = "mlx-community/bge-small-en-v1.5-bf16"

// Info names the package, model and model revision that made a set of vectors. Vectors from different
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

// Proc runs the embedder process: $REDE_TEST_EMBED when set, for tests, else $REDE_PYTHON with the script.
type Proc struct{ Timeout time.Duration }

// FromEnv returns the embedder the environment names, or an error that says how to set one up.
func FromEnv() (Embedder, error) {
	if os.Getenv("REDE_TEST_EMBED") != "" {
		return Proc{}, nil
	}
	if os.Getenv("REDE_PYTHON") == "" {
		return nil, errors.New("REDE_PYTHON is not set; make the venv the README describes and set REDE_PYTHON " +
			"to its python")
	}
	return Proc{}, nil
}

func model() string {
	if m := os.Getenv("REDE_EMBED_MODEL"); m != "" {
		return m
	}
	return DefaultModel
}

// Embed runs the process once with texts and returns its info and each text's vectors, each scaled to
// length 1.
func (p Proc) Embed(texts []string) (Info, [][][]float32, error) {
	return p.embed(texts, os.Getenv("REDE_PYTHON"), model(), os.Environ(), os.Getenv("REDE_TEST_EMBED"))
}

func (p Proc) embed(texts []string, python, modelID string, env []string, testCmd string) (Info, [][][]float32, error) {
	ctx := context.Background()
	if p.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.Timeout)
		defer cancel()
	}
	var cmd *exec.Cmd
	if testCmd != "" {
		cmd = exec.CommandContext(ctx, testCmd, modelID)
	} else {
		cmd = exec.CommandContext(ctx, python, "-I", "-B", "-c", script, modelID)
	}
	cmd.Env = append(env, "HF_HUB_OFFLINE=1", "TRANSFORMERS_OFFLINE=1")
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
		return Info{}, nil, fmt.Errorf("the embedder failed: %v%s", err, tail(stderr.String()))
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	var info Info
	if !sc.Scan() || json.Unmarshal(sc.Bytes(), &info) != nil || info.Model == "" {
		return Info{}, nil, fmt.Errorf("the embedder printed no info line%s", tail(stderr.String()))
	}
	vecs := make([][][]float32, 0, len(texts))
	for sc.Scan() {
		var ws [][]float32
		if err := json.Unmarshal(sc.Bytes(), &ws); err != nil || len(ws) == 0 || len(ws[0]) == 0 {
			return Info{}, nil, fmt.Errorf("the embedder printed a line that is no list of vectors")
		}
		for i := range ws {
			ws[i] = Normalize(ws[i])
		}
		vecs = append(vecs, ws)
	}
	if len(vecs) != len(texts) {
		return Info{}, nil, fmt.Errorf("the embedder gave %d vectors for %d texts%s", len(vecs), len(texts),
			tail(stderr.String()))
	}
	return info, vecs, nil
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
