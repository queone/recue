"""Inspect the selected interpreter and cached model without downloading anything."""
import importlib.metadata
import json
import platform
import re
import sys
from pathlib import Path


def inspect(model):
    result = {"version": platform.python_version(), "prefix": sys.prefix}
    try:
        import mlx.core
        import numpy
        from mlx_embeddings.utils import load

        result["package"] = importlib.metadata.version("mlx-embeddings")
    except Exception as error:
        result["packageError"] = str(error)

    try:
        from huggingface_hub import snapshot_download
        from huggingface_hub.errors import LocalEntryNotFoundError
    except ImportError as error:
        result["cacheError"] = str(error)
        return result
    try:
        path = Path(snapshot_download(model, local_files_only=True))
        result["snapshot"] = str(path)
        # Hints for repairing a failed load. The actual embed decides readiness.
        if not (path / "config.json").is_file():
            result["missing"] = "config.json"
        elif not any(p.is_file() for p in path.rglob("*.safetensors")):
            result["missing"] = "model weights"
        elif not any((path / name).is_file() for name in
                     ("tokenizer.json", "vocab.txt", "vocab.json", "tokenizer.model",
                      "sentencepiece.bpe.model", "spiece.model")):
            result["missing"] = "tokenizer vocabulary"
        elif (path / "vocab.json").is_file() and not (path / "tokenizer.json").is_file() and not (path / "merges.txt").is_file():
            result["missing"] = "merges.txt"
        else:
            # The names carry the total even if an interrupted download has no index.
            for weight in path.glob("*.safetensors"):
                parts = re.fullmatch(r"(.+)-(\d+)-of-(\d+)\.safetensors", weight.name)
                if parts:
                    prefix, number, total = parts.groups()
                    series = {p.name for p in path.glob("*.safetensors") if p.is_file()}
                    if any(f"{prefix}-{n:0{len(number)}d}-of-{total}.safetensors" not in series
                           for n in range(1, int(total) + 1)):
                        result["missing"] = "weight shard"
                    break
            settings = path / "tokenizer_config.json"
            if settings.is_file():
                for key, value in json.loads(settings.read_text()).items():
                    if key.endswith("_file") and isinstance(value, str) and not (path / value).is_file():
                        result["missing"] = value
            for index in path.glob("*.safetensors.index.json"):
                shards = json.loads(index.read_text())["weight_map"].values()
                if any(not (path / shard).is_file() for shard in set(shards)):
                    result["missing"] = "weight shard"
    except LocalEntryNotFoundError:
        result["missing"] = "cached snapshot"
    except Exception as error:
        result["cacheError"] = str(error)
    return result


print(json.dumps(inspect(sys.argv[1])))
