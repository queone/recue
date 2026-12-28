"""rede's embedder: read texts as JSON lines on stdin, write one info line, then one line per text.

The first output line is {"package": ..., "model": ..., "revision": ...}. Each later line is a JSON list of
vectors for the text on the same input line: one vector, or one per window when the text passes the model's
token limit, so no words are dropped. The model loads with the Hugging Face hub offline, so it must be
downloaded first.
"""
import json
import os
import sys

os.environ.setdefault("HF_HUB_OFFLINE", "1")
os.environ.setdefault("TRANSFORMERS_OFFLINE", "1")

MAX_TOKENS = 512


def main():
    model_id = sys.argv[1]
    texts = [json.loads(line)["text"] for line in sys.stdin if line.strip()]

    import importlib.metadata

    import mlx.core as mx
    import numpy as np
    from huggingface_hub import snapshot_download
    from mlx_embeddings.utils import load

    path = snapshot_download(model_id, local_files_only=True)
    info = {
        # The pooling and windows are part of what made the vectors.
        "package": "mlx-embeddings " + importlib.metadata.version("mlx-embeddings") + ", cls pooling, windows",
        "model": model_id,
        "revision": os.path.basename(os.path.normpath(path)),
    }
    print(json.dumps(info), flush=True)
    if not texts:
        return
    model, tokenizer = load(path)
    tok = getattr(tokenizer, "_tokenizer", tokenizer)
    cls, sep, pad = tok.cls_token_id, tok.sep_token_id, tok.pad_token_id or 0
    room = MAX_TOKENS - 2

    # Each text becomes one or more windows of token IDs, each within the model's limit.
    windows, owner = [], []
    for i, t in enumerate(texts):
        ids = tok(t, add_special_tokens=False)["input_ids"]
        for start in range(0, max(len(ids), 1), room):
            windows.append([cls] + ids[start : start + room] + [sep])
            owner.append(i)

    out_vecs = [[] for _ in texts]
    for b in range(0, len(windows), 16):
        batch = windows[b : b + 16]
        width = max(len(w) for w in batch)
        ids = np.full((len(batch), width), pad, dtype=np.int32)
        # An integer mask fails in MLX's attention, so it goes in as the model's float type.
        mask = np.zeros((len(batch), width), dtype=np.float32)
        for j, w in enumerate(batch):
            ids[j, : len(w)] = w
            mask[j, : len(w)] = 1
        out = model(mx.array(ids), attention_mask=mx.array(mask))
        # BGE models embed a text as the first token's final state, the [CLS] token, as their model card
        # says. rede scales each vector to length 1.
        vecs = out.last_hidden_state[:, 0, :].tolist()
        for j, v in enumerate(vecs):
            out_vecs[owner[b + j]].append(v)
    for vs in out_vecs:
        print(json.dumps(vs), flush=True)


if __name__ == "__main__":
    main()
