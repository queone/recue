package watch

import (
	"testing"

	"github.com/queone/rede/internal/embed"
)

type newRuntime struct {
	count int
	seen  map[string]int
}

func (e *newRuntime) Embed(texts []string) (embed.Info, [][][]float32, error) {
	e.count += len(texts)
	for _, t := range texts {
		e.seen[t]++
	}
	v := make([][][]float32, len(texts))
	for i := range v {
		v[i] = [][]float32{{0, 1}}
	}
	return embed.Pinned.Info, v, nil
}

// An index saved by the Python runtime loads, and its vectors are rebuilt once under the new runtime.
func TestIndexFromPythonRuntimeIsRebuilt(t *testing.T) {
	t.Parallel()
	python := embed.Info{Package: "mlx-embeddings 0.1.0, cls pooling, windows",
		Model: "mlx-community/bge-small-en-v1.5-bf16", Revision: "abc"}
	s := LiveStore{Dir: t.TempDir()}
	old := [][]float32{{1, 0}}
	err := s.Update(func(d *LiveData) error {
		d.Info = python
		d.Compass = []Entry{{Text: "Ask before removing the preview.", Vecs: old}, {Text: "Keep the cache.", Vecs: old}}
		d.Trail = []Version{{AC: "gavel/ac1.md", Repo: "a", Writer: "a", Text: "the plan", Rebuilt: true,
			Model: python, Vectors: old}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.Read()
	if err != nil || d.Info != python || len(d.Compass) != 2 || len(d.Trail) != 1 {
		t.Fatalf("old index did not load: %v %+v", err, d.Info)
	}
	emb := &newRuntime{seen: map[string]int{}}
	if err := vectorize(&d, emb); err != nil {
		t.Fatal(err)
	}
	if emb.seen["Ask before removing the preview."] != 1 || emb.seen["Keep the cache."] != 1 ||
		d.Info != embed.Pinned.Info || d.Compass[0].Vecs[0][1] != 1 || d.Compass[1].Vecs[0][1] != 1 {
		t.Fatalf("first refresh embedded %d goals under %+v", emb.count, d.Info)
	}
	if err := vectorize(&d, emb); err != nil || emb.count != 2 {
		t.Fatalf("second refresh embedded %d more goals: %v", emb.count-2, err)
	}
	v, err := VersionVectors(d, Version{Text: "the plan"}, Scope{Sources: []string{"a"}}, emb)
	if err != nil || emb.count != 3 || v[0][1] != 1 {
		t.Fatalf("a trail vector from the old runtime was reused: %v %v", v, err)
	}
}
