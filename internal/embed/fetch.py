"""Fetch the selected MLX model's runtime files into the Hub cache."""
import json
import re
import sys
from pathlib import Path

from huggingface_hub import list_repo_files, snapshot_download


def fetch_model(model, revision):
    # Resolve the branch through the Hub so a new cache also gets the offline ref.
    # Pin later downloads to the same revision, including repairs of older snapshots.
    path = Path(snapshot_download(model, revision=revision, allow_patterns=[
        "config.json", "tokenizer_config.json", "model.safetensors.index.json",
    ]))
    revision = path.name
    files = set(list_repo_files(model, revision=revision))
    wanted = {"tokenizer.json", "special_tokens_map.json", "added_tokens.json"}
    if "tokenizer.json" not in files:
        wanted.update({"tokenizer.model", "vocab.txt", "vocab.json", "merges.txt",
                       "sentencepiece.bpe.model", "spiece.model"})
    settings = path / "tokenizer_config.json"
    if settings.is_file():
        wanted.update(value for key, value in json.loads(settings.read_text()).items()
                      if key.endswith("_file") and isinstance(value, str))
    index = path / "model.safetensors.index.json"
    if index.is_file():
        wanted.update(json.loads(index.read_text())["weight_map"].values())
    else:
        for prefix in ("model", "weights", "weight"):
            single = prefix + ".safetensors"
            if single in files:
                wanted.add(single)
                break
            shards = {name for name in files if re.fullmatch(prefix + r"-\d+-of-\d+\.safetensors", name)}
            if shards:
                wanted.update(shards)
                break
    missing = sorted(name for name in files & wanted if not (path / name).is_file())
    if missing:
        snapshot_download(model, revision=revision, allow_patterns=missing)


fetch_model(sys.argv[1], sys.argv[2] or None)
