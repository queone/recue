package embed

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"unsafe"
)

// MaxTokens is the model's window, special tokens included.
const MaxTokens = 512

// infoLine is the child's first output line: the identity of its vectors and the device that made them.
type infoLine struct {
	Info
	Device string `json:"device,omitempty"`
}

// Serve is the embedding child: it reads texts as JSON lines, prints one info line, then one JSON list of
// window vectors per text. An empty input gets the info line alone and loads nothing.
func Serve(in io.Reader, out io.Writer) error {
	p, err := ActivePins()
	if err != nil {
		return err
	}
	var texts []string
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var t struct{ Text string }
		if err := json.Unmarshal(sc.Bytes(), &t); err != nil {
			return fmt.Errorf("read input: %w", err)
		}
		texts = append(texts, t.Text)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	w := bufio.NewWriter(out)
	defer w.Flush()
	enc := json.NewEncoder(w)
	if len(texts) == 0 {
		return enc.Encode(infoLine{Info: p.Info})
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	return serve(enc, p, DataDir(home), texts)
}

func serve(enc *json.Encoder, p Pins, data string, texts []string) error {
	if err := p.present(data); err != nil {
		return fmt.Errorf("%w; run recue doc", err)
	}
	m, err := openModel(p, data)
	if err != nil {
		return err
	}
	if err := enc.Encode(infoLine{Info: p.Info, Device: m.device}); err != nil {
		return err
	}
	for _, t := range texts {
		var vs [][]float32
		for _, win := range windows(m.tokens(t), m.cls, m.sep) {
			v, err := m.embed(win)
			if err != nil {
				return err
			}
			vs = append(vs, v)
		}
		if err := enc.Encode(vs); err != nil {
			return err
		}
	}
	return nil
}

// windows splits a text's tokens into windows of at most MaxTokens, each opening with cls and closing with
// sep, so no token is dropped. An empty text gets one window.
func windows(ids []int32, cls, sep int32) [][]int32 {
	room := MaxTokens - 2
	var out [][]int32
	for start := 0; start < max(len(ids), 1); start += room {
		end := min(start+room, len(ids))
		w := append([]int32{cls}, ids[start:end]...)
		out = append(out, append(w, sep))
	}
	return out
}

// tokenize reads a text as plain text: it adds no special tokens and parses none, so a "[SEP]" in a
// session is words, not a control token.
func tokenize(tok func(text string, addSpecial, parseSpecial bool) []int32, text string) []int32 {
	return tok(text, false, false)
}

// setContext sets what makes the vectors: one 512-token window per call, CLS pooling, embeddings out.
func setContext(p contextParams) contextParams {
	p.NCtx, p.NBatch, p.NUbatch, p.NSeqMax = MaxTokens, MaxTokens, MaxTokens, 1
	p.PoolingType = poolingCLS
	p.Embeddings = true
	return p
}

// setModel asks for every layer offloaded, and only to the given NULL-terminated device list.
func setModel(p modelParams, devices unsafe.Pointer) modelParams {
	p.NGpuLayers = allGPULayers
	p.Devices = devices
	return p
}

type loaded struct {
	api               *api
	ctx, model, vocab uintptr
	cls, sep          int32
	dims              int32
	encode            bool
	device            string
}

// openModel loads the pinned library from its absolute folder, with no backend search. It selects the
// Metal device and requires llama.cpp to report N/N layers offloaded when loading the model, before any
// inference. Individual operations may still run on the CPU.
func openModel(p Pins, data string) (*loaded, error) {
	a, err := loadAPI(p.LibraryPath(data))
	if err != nil {
		return nil, fmt.Errorf("load %s: %w; run recue doc", p.LibraryPath(data), err)
	}
	a.logSet(logCallback(), 0)
	// The libraries link their backends, so the registry is already full and nothing is searched.
	a.backendInit()
	m := &loaded{api: a}
	var metal uintptr
	for i := range a.devCount() {
		d := a.devGet(i)
		t := a.devType(d)
		if name := goString(a.devName(d)); (t == deviceGPU || t == deviceIGPU) && strings.HasPrefix(name, "MTL") {
			metal, m.device = d, name
			break
		}
	}
	if metal == 0 || !a.supportsGPU() {
		return nil, errors.New("no Metal device is available; recue needs an Apple Silicon GPU")
	}
	devs, unpin := pinDevices([]uintptr{metal, 0})
	m.model = a.modelLoad(p.ModelPath(data), setModel(a.modelDefaultParams(), devs))
	unpin()
	loadLog.Lock()
	log := loadLog.String()
	loadLog.Unlock()
	if m.model == 0 {
		return nil, fmt.Errorf("load %s failed; run recue doc", p.ModelPath(data))
	}
	if !allOffloaded(log) {
		return nil, errors.New("llama.cpp did not report N/N layers offloaded to Metal when loading the model")
	}
	if m.ctx = a.initFromModel(m.model, setContext(a.contextDefaultParam())); m.ctx == 0 {
		return nil, errors.New("could not start the model")
	}
	m.vocab = a.modelVocab(m.model)
	m.cls, m.sep = a.vocabBOS(m.vocab), a.vocabSEP(m.vocab)
	if m.sep < 0 {
		m.sep = a.vocabEOS(m.vocab)
	}
	if m.cls < 0 || m.sep < 0 {
		return nil, errors.New("the model has no CLS or SEP token")
	}
	m.dims = a.nEmbd(m.model)
	m.encode = a.hasEncoder(m.model) && !a.hasDecoder(m.model)
	return m, nil
}

func (m *loaded) tokens(text string) []int32 {
	return tokenize(func(t string, add, special bool) []int32 {
		buf := append([]byte(t), 0)
		n := -m.api.tokenize(m.vocab, &buf[0], int32(len(t)), nil, 0, add, special)
		if n <= 0 {
			return nil
		}
		out := make([]int32, n)
		got := m.api.tokenize(m.vocab, &buf[0], int32(len(t)), &out[0], n, add, special)
		return out[:max(got, 0)]
	}, text)
}

// embed runs one window and copies out its pooled vector, the first token's final state.
func (m *loaded) embed(win []int32) ([]float32, error) {
	if mem := m.api.getMemory(m.ctx); mem != 0 {
		m.api.memoryClear(mem, true)
	}
	// The batch points at win while C reads it.
	var pin runtime.Pinner
	pin.Pin(&win[0])
	defer pin.Unpin()
	b := m.api.batchGetOne(&win[0], int32(len(win)))
	var ret int32
	if m.encode {
		ret = m.api.encode(m.ctx, b)
	} else {
		ret = m.api.decode(m.ctx, b)
	}
	if ret != 0 {
		return nil, fmt.Errorf("the model failed on a window of %d tokens (code %d)", len(win), ret)
	}
	v := m.api.embeddingsSeq(m.ctx, 0)
	if v == nil || m.dims <= 0 {
		return nil, errors.New("the model returned no vector")
	}
	return append([]float32(nil), unsafe.Slice(v, m.dims)...), nil
}
