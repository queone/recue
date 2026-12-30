package embed

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The types below copy the structs of llama.cpp b13368's include/llama.h field by field, so purego can
// pass them by value. Go lays them out as C does: the same field types in the same order. A change of
// build pin must recheck them against that build's header.

// modelParams is struct llama_model_params.
type modelParams struct {
	Devices             unsafe.Pointer // NULL-terminated ggml_backend_dev_t list
	TensorBuftOverrides uintptr
	NGpuLayers          int32
	SplitMode           int32
	LoadMode            int32
	LazyMode            int32
	MainGpu             int32
	TensorSplit         uintptr
	ProgressCallback    uintptr
	ProgressUserData    uintptr
	KvOverrides         uintptr
	VocabOnly           bool
	CheckTensors        bool
	UseExtraBufts       bool
	NoHost              bool
	NoAlloc             bool
	LoadMTP             bool
}

// contextParams is struct llama_context_params.
type contextParams struct {
	NCtx, NBatch, NUbatch, NSeqMax, NRsSeq, NOutputsMax, NOutputsMaxPerSeq uint32
	NThreads, NThreadsBatch                                                int32
	CtxType, RopeScalingType, PoolingType, AttentionType, FlashAttnType    int32
	RopeFreqBase, RopeFreqScale, YarnExtFactor, YarnAttnFactor             float32
	YarnBetaFast, YarnBetaSlow                                             float32
	YarnOrigCtx                                                            uint32
	CbEval, CbEvalUserData                                                 uintptr
	TypeK, TypeV                                                           int32
	MoeCacheSize                                                           uint64
	MoeCacheCPUShare                                                       float32
	AbortCallback, AbortCallbackData                                       uintptr
	Embeddings, OffloadKQV, NoPerf, OpOffload, SwaFull, KVUnified          bool
	Samplers                                                               uintptr
	NSamplers                                                              uint64
	CtxOther                                                               uintptr
}

// batch is struct llama_batch.
type batch struct {
	NTokens int32
	Token   *int32
	Embd    uintptr
	Pos     uintptr
	NSeqID  uintptr
	SeqID   uintptr
	Logits  uintptr
}

const (
	poolingCLS    = 2 // LLAMA_POOLING_TYPE_CLS
	deviceGPU     = 1 // GGML_BACKEND_DEVICE_TYPE_GPU
	deviceIGPU    = 2 // GGML_BACKEND_DEVICE_TYPE_IGPU
	allGPULayers  = 999
	logLevelError = 4
)

// api holds the llama.cpp functions recue calls.
type api struct {
	backendInit         func()
	logSet              func(cb, user uintptr)
	devCount            func() uint64
	devGet              func(i uint64) uintptr
	devName             func(d uintptr) *byte
	devType             func(d uintptr) int32
	supportsGPU         func() bool
	modelDefaultParams  func() modelParams
	contextDefaultParam func() contextParams
	modelLoad           func(path string, p modelParams) uintptr
	initFromModel       func(model uintptr, p contextParams) uintptr
	modelVocab          func(model uintptr) uintptr
	vocabBOS, vocabSEP  func(vocab uintptr) int32
	vocabEOS            func(vocab uintptr) int32
	tokenize            func(vocab uintptr, text *byte, n int32, out *int32, max int32, addSpecial, parseSpecial bool) int32
	nEmbd               func(model uintptr) int32
	hasEncoder          func(model uintptr) bool
	hasDecoder          func(model uintptr) bool
	getMemory           func(ctx uintptr) uintptr
	memoryClear         func(mem uintptr, data bool)
	batchGetOne         func(tokens *int32, n int32) batch
	decode, encode      func(ctx uintptr, b batch) int32
	embeddingsSeq       func(ctx uintptr, seq int32) *float32
}

// loadAPI opens libllama by its absolute path in the pinned folder. Its own dependencies load from the
// same folder through @loader_path, so nothing is searched for.
func loadAPI(dir string) (*api, error) {
	h, err := purego.Dlopen(filepath.Join(dir, "libllama.1.dylib"), purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, err
	}
	a := &api{}
	for name, fn := range map[string]any{
		"llama_backend_init": &a.backendInit, "llama_log_set": &a.logSet,
		"ggml_backend_dev_count": &a.devCount, "ggml_backend_dev_get": &a.devGet,
		"ggml_backend_dev_name": &a.devName, "ggml_backend_dev_type": &a.devType,
		"llama_supports_gpu_offload": &a.supportsGPU, "llama_model_default_params": &a.modelDefaultParams,
		"llama_context_default_params": &a.contextDefaultParam, "llama_model_load_from_file": &a.modelLoad,
		"llama_init_from_model": &a.initFromModel, "llama_model_get_vocab": &a.modelVocab,
		"llama_vocab_bos": &a.vocabBOS, "llama_vocab_sep": &a.vocabSEP, "llama_vocab_eos": &a.vocabEOS,
		"llama_tokenize": &a.tokenize, "llama_model_n_embd": &a.nEmbd,
		"llama_model_has_encoder": &a.hasEncoder, "llama_model_has_decoder": &a.hasDecoder,
		"llama_get_memory": &a.getMemory, "llama_memory_clear": &a.memoryClear,
		"llama_batch_get_one": &a.batchGetOne, "llama_decode": &a.decode, "llama_encode": &a.encode,
		"llama_get_embeddings_seq": &a.embeddingsSeq,
	} {
		sym, err := purego.Dlsym(h, name)
		if err != nil {
			return nil, fmt.Errorf("the library lacks %s: %w", name, err)
		}
		purego.RegisterFunc(fn, sym)
	}
	return a, nil
}

func goString(p *byte) string {
	if p == nil {
		return ""
	}
	var b []byte
	for q := unsafe.Pointer(p); *(*byte)(q) != 0; q = unsafe.Add(q, 1) {
		b = append(b, *(*byte)(q))
	}
	return string(b)
}

// offloadLine is the line llama.cpp b13368 logs after it places the model's layers.
var offloadLine = regexp.MustCompile(`offloaded (\d+)/(\d+) layers to GPU`)

// allOffloaded reports whether a load log says every layer went to the GPU.
func allOffloaded(log string) bool {
	m := offloadLine.FindStringSubmatch(log)
	if m == nil {
		return false
	}
	got, _ := strconv.Atoi(m[1])
	total, _ := strconv.Atoi(m[2])
	return total > 0 && got == total
}

// loadLog collects the library's log during the model load. Errors also go to stderr, which the
// parent shows when the child fails.
var loadLog struct {
	sync.Mutex
	strings.Builder
}

// logCallback makes the C log callback on first use, so only the embedding child creates one.
var logCallback = sync.OnceValue(func() uintptr {
	return purego.NewCallback(func(level int32, text *byte, _ uintptr) {
		s := goString(text)
		loadLog.Lock()
		loadLog.WriteString(s)
		loadLog.Unlock()
		if level == logLevelError {
			fmt.Fprint(os.Stderr, s)
		}
	})
})

// pinDevices keeps a NULL-terminated device list in place while C reads it.
func pinDevices(devs []uintptr) (unsafe.Pointer, func()) {
	var p runtime.Pinner
	p.Pin(&devs[0])
	return unsafe.Pointer(&devs[0]), p.Unpin
}
