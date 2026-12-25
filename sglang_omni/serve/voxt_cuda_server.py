#!/usr/bin/env python3
"""Voxt-compatible supervised speech & VAD server for Linux NVIDIA CUDA.

Implements the exact lifecycle and loopback HTTP/WebSocket contract expected by
Voxt/internal/omni so that Voxt on Linux (Ubuntu LTS Wayland + CUDA) reuses
sglang-omni's CUDA speech models without Apple MLX:

Lifecycle:
  - Accepts Voxt's supervised flags (--supervised, --host, --port 0,
    --model-directory, --model-kind, --startup-timeout-s, --first-decode-ms,
    --decode-interval-ms, --max-segment-seconds, --cache-limit-mb,
    --draft-model-path, --draft-bits).
  - Emits one JSON ready line on stdout:
      {"event":"ready","host":"127.0.0.1","port":<p>,"model_name":...,"server_pid":...}
  - Exits cleanly when stdin receives {"command":"shutdown"} or closes (EOF).

Endpoints:
  - GET  /health
  - POST /v1/audio/transcriptions   (SSE with 250ms heartbeats + transcript.text.done)
  - WS   /v1/realtime               (manual-turn streaming transcription)
  - POST /v1/vad/speech_timestamps  (Silero VAD v6 offline speech ranges)
  - WS   /v1/vad/stream             (Silero VAD v6 512-sample float32 stream)

Backends (--backend or VOXT_CUDA_BACKEND):
  - auto (default): uses VOXT_CUDA_BACKEND_URL sglang-omni proxy if set, else
    loads CUDA PyTorch/transformers/faster-whisper/silero_vad when CUDA is
    available, else raises a clear diagnostic (or runs mock if requested).
  - sglang-proxy: proxies transcription to a running sglang-omni CUDA server
    at --backend-url / $VOXT_CUDA_BACKEND_URL.
  - hf-cuda: loads the mapped CUDA checkpoint directly onto torch CUDA.
  - mock: deterministic CPU test backend for CI and non-GPU verification.
"""

from __future__ import annotations

import argparse
import asyncio
import base64
import json
import math
import os
import re
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time
import traceback
import urllib.request
from dataclasses import dataclass
from pathlib import Path
from typing import Any

# Automatic mapping from Voxt's macOS MLX catalog repo names to Linux CUDA
# HuggingFace checkpoints served by sglang-omni / PyTorch CUDA.
MLX_TO_CUDA_REPOS: dict[str, str] = {
    "mlx-community/Qwen3-ASR-1.7B-8bit": "Qwen/Qwen3-ASR-1.7B",
    "mlx-community/Qwen3-ASR-1.7B-6bit": "Qwen/Qwen3-ASR-1.7B",
    "mlx-community/Qwen3-ASR-0.6B-4bit": "Qwen/Qwen3-ASR-0.6B",
    "mlx-community/whisper-large-v3-turbo": "openai/whisper-large-v3-turbo",
    "mlx-community/whisper-large-v3-mlx": "openai/whisper-large-v3",
    "mlx-community/whisper-small-mlx": "openai/whisper-small",
    "mlx-community/parakeet-tdt-0.6b-v3": "nvidia/parakeet-tdt-0.6b-v3",
    "mlx-community/SenseVoiceSmall": "FunAudioLLM/SenseVoiceSmall",
    "beshkenadze/cohere-transcribe-03-2026-mlx-fp16": "CohereLabs/cohere-transcribe-03-2026",
    "mlx-community/nemotron-3.5-asr-streaming-0.6b-8bit": "nvidia/nemotron-speech-streaming-en-0.6b",
    "mlx-community/silero-vad-v6": "snakers4/silero-vad",
}

DEFAULT_CUDA_REPO_BY_KIND: dict[str, str] = {
    "qwen3_asr": "Qwen/Qwen3-ASR-1.7B",
    "whisper": "openai/whisper-large-v3-turbo",
    "parakeet": "nvidia/parakeet-tdt-0.6b-v3",
    "sensevoice": "FunAudioLLM/SenseVoiceSmall",
    "cohere_transcribe": "CohereLabs/cohere-transcribe-03-2026",
    "nemotron_asr": "nvidia/nemotron-speech-streaming-en-0.6b",
    "moss_transcribe_diarize": "OpenMOSS-Team/MOSS-Transcribe-Diarize",
    "silero_vad": "snakers4/silero-vad",
}

# Verified immutable HuggingFace Git commit SHAs for supply-chain pinning.
# Local directories downloaded by Voxt's Go catalog (already pinned there)
# load directly from disk without a remote revision. Override via VOXT_CUDA_REVISION.
PINNED_CUDA_REVISIONS: dict[str, str] = {
    "Qwen/Qwen3-ASR-1.7B": "7278e1e70fe206f11671096ffdd38061171dd6e5",
    "Qwen/Qwen3-ASR-0.6B": "5eb144179a02acc5e5ba31e748d22b0cf3e303b0",
    "openai/whisper-large-v3-turbo": "41f01f3fe87f28c78e2fbf8b568835947dd65ed9",
    "openai/whisper-large-v3": "06f233fe06e710322aca913c1bc4249a0d71fce1",
    "openai/whisper-small": "973afd24965f72e36ca33b3055d56a652f456b4d",
    "OpenMOSS-Team/MOSS-Transcribe-Diarize": "704aa4a9c304e8520be88901e0d1960158ef5b15",
}


def resolve_cuda_revision(model_id: str) -> str | None:
    """Return the pinned HuggingFace commit SHA for remote repos, or None for local dirs."""
    if Path(model_id).is_dir():
        return None
    override = os.environ.get("VOXT_CUDA_REVISION", "").strip()
    if override:
        return override
    return PINNED_CUDA_REVISIONS.get(model_id)


def should_trust_remote_code(model_kind: str) -> bool:
    """Only enable trust_remote_code for pinned custom-architecture models or explicit opt-in."""
    if model_kind == "moss_transcribe_diarize":
        return True
    return os.environ.get("VOXT_CUDA_TRUST_REMOTE_CODE", "").strip().lower() in ("1", "true", "yes")


def resolve_cuda_model_id(model_directory: str, model_kind: str) -> str:
    """Resolve a Voxt model directory into a Linux CUDA checkpoint path or HF ID."""
    override = os.environ.get("VOXT_CUDA_MODEL_ID", "").strip()
    if override:
        return override
    # Check if the directory itself contains non-MLX PyTorch/safetensors config.
    p = Path(model_directory)
    if p.is_dir() and (p / "config.json").is_file():
        norm = str(p).replace("\\", "/")
        for mlx_repo, cuda_repo in MLX_TO_CUDA_REPOS.items():
            cache_slug = "models--" + mlx_repo.replace("/", "--")
            if cache_slug in norm:
                return cuda_repo
        return str(p)
    norm = model_directory.replace("\\", "/")
    for mlx_repo, cuda_repo in MLX_TO_CUDA_REPOS.items():
        if mlx_repo in norm or ("models--" + mlx_repo.replace("/", "--")) in norm:
            return cuda_repo
    return DEFAULT_CUDA_REPO_BY_KIND.get(model_kind, model_directory)


def pcm16_rms(pcm: bytes) -> float:
    n = len(pcm) // 2
    if n == 0:
        return 0.0
    samples = struct.unpack(f"<{n}h", pcm[: n * 2])
    acc = sum((s / 32768.0) ** 2 for s in samples)
    return math.sqrt(acc / n)


def float32_rms(raw: bytes) -> float:
    n = len(raw) // 4
    if n == 0:
        return 0.0
    k = min(n, 512)
    start = (n - k) * 4
    samples = struct.unpack(f"<{k}f", raw[start : start + k * 4])
    acc = sum(v * v for v in samples)
    return math.sqrt(acc / k)


@dataclass
class TranscriptionResult:
    text: str
    language: str = "Chinese"
    finish_reason: str = "stop"
    token_count: int = 0
    segments: list[dict[str, Any]] | None = None


class SpeechBackend:
    """Abstract inference engine behind Voxt's CUDA bridge endpoints."""

    def __init__(self, model_name: str, model_kind: str) -> None:
        self.model_name = model_name
        self.model_kind = model_kind
        self._infer_lock = threading.Lock()
        self._final_pending = 0
        self._pending_lock = threading.Lock()

    def transcribe_wav(
        self, wav_bytes: bytes, language: str = "", prompt: str = ""
    ) -> TranscriptionResult:
        raise NotImplementedError

    def transcribe_final(
        self, wav_bytes: bytes, language: str = "", prompt: str = ""
    ) -> TranscriptionResult:
        """Serialize Final inference and give it priority over realtime previews."""
        with self._pending_lock:
            self._final_pending += 1
        try:
            with self._infer_lock:
                return self.transcribe_wav(wav_bytes, language, prompt)
        finally:
            with self._pending_lock:
                self._final_pending -= 1

    def transcribe_preview(
        self, wav_bytes: bytes, language: str = "", prompt: str = ""
    ) -> TranscriptionResult | None:
        """Best-effort preview: skip immediately if busy or a Final is waiting."""
        with self._pending_lock:
            if self._final_pending > 0:
                return None
        if not self._infer_lock.acquire(blocking=False):
            return None
        try:
            return self.transcribe_wav(wav_bytes, language, prompt)
        finally:
            self._infer_lock.release()

    def vad_timestamps(self, wav_bytes: bytes, threshold: float = 0.5) -> list[dict[str, int]]:
        pcm = wav_bytes[44:] if wav_bytes[:4] == b"RIFF" and len(wav_bytes) > 44 else wav_bytes
        out: list[dict[str, int]] = []
        chunk_bytes = 512 * 2
        rms_thresh = 0.02
        for i in range(len(pcm) // chunk_bytes):
            chunk = pcm[i * chunk_bytes : (i + 1) * chunk_bytes]
            if pcm16_rms(chunk) < rms_thresh:
                continue
            start_s, end_s = i * 512, (i + 1) * 512
            if out and out[-1]["end"] == start_s:
                out[-1]["end"] = end_s
            else:
                out.append({"start": start_s, "end": end_s})
        return out

    def vad_stream_prob(self, float32_chunk: bytes) -> float:
        return 0.9 if float32_rms(float32_chunk) >= 0.02 else 0.05


_MOSS_SEG_RE = re.compile(
    r"\[(\d+(?:\.\d+)?)\]\[([A-Za-z0-9_]+)\](.*?)\[(\d+(?:\.\d+)?)\]",
    re.DOTALL,
)


def parse_moss_segments(raw_text: str) -> tuple[str, list[dict[str, Any]] | None]:
    """Parse MOSS-Transcribe-Diarize '[start][S01]text[end]' output into segments."""
    matches = list(_MOSS_SEG_RE.finditer(raw_text or ""))
    if not matches:
        return (raw_text or "").strip(), None
    segments: list[dict[str, Any]] = []
    plain_parts: list[str] = []
    for m in matches:
        start_s = float(m.group(1))
        speaker = m.group(2).strip()
        text = m.group(3).strip()
        end_s = float(m.group(4))
        if not text:
            continue
        segments.append(
            {"start": start_s, "end": max(end_s, start_s), "speaker": speaker, "text": text}
        )
        plain_parts.append(text)
    if not segments:
        return (raw_text or "").strip(), None
    return "\n".join(plain_parts), segments


class SileroFallbackVADBackend(SpeechBackend):
    """Pure-Python RMS VAD fallback when torch/silero_vad is not installed."""

    pass


class MockBackend(SpeechBackend):
    """Deterministic zero-GPU backend for CI and non-GPU Linux verification."""

    def transcribe_wav(
        self, wav_bytes: bytes, language: str = "", prompt: str = ""
    ) -> TranscriptionResult:
        pcm = wav_bytes[44:] if wav_bytes[:4] == b"RIFF" and len(wav_bytes) > 44 else wav_bytes
        secs = round(len(pcm) / (16000 * 2), 2)
        lang = language or "Chinese"
        text = f"[cuda-mock:{self.model_kind}] audio {secs}s"
        segs = None
        if self.model_kind == "moss_transcribe_diarize":
            segs = [{"start": 0.0, "end": max(secs, 0.1), "speaker": "S01", "text": text}]
        return TranscriptionResult(
            text=text, language=lang, token_count=max(len(text.split()), 1), segments=segs
        )


class SGLangOmniProxyBackend(SpeechBackend):
    """Proxies Voxt requests to a running sglang-omni CUDA server."""

    def __init__(self, model_name: str, model_kind: str, base_url: str) -> None:
        super().__init__(model_name, model_kind)
        self.base_url = base_url.rstrip("/")

    def transcribe_wav(
        self, wav_bytes: bytes, language: str = "", prompt: str = ""
    ) -> TranscriptionResult:
        boundary = "----VoxtCudaBridgeBoundary"
        parts: list[bytes] = []

        def add_field(name: str, value: str) -> None:
            parts.append(
                f"--{boundary}\r\nContent-Disposition: form-data; name=\"{name}\"\r\n\r\n{value}\r\n".encode()
            )

        add_field("model", self.model_name)
        add_field("response_format", "verbose_json")
        if language:
            add_field("language", language)
        if prompt:
            add_field("prompt", prompt)
        parts.append(
            f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"audio.wav\"\r\n"
            f"Content-Type: audio/wav\r\n\r\n".encode()
            + wav_bytes
            + b"\r\n"
        )
        parts.append(f"--{boundary}--\r\n".encode())
        body = b"".join(parts)

        req = urllib.request.Request(
            f"{self.base_url}/v1/audio/transcriptions",
            data=body,
            headers={"Content-Type": f"multipart/form-data; boundary={boundary}"},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=120) as resp:
            payload = json.loads(resp.read().decode("utf-8"))
        text = payload.get("text", "")
        lang = payload.get("language") or language or "Chinese"
        segs = payload.get("segments")
        return TranscriptionResult(
            text=text, language=lang, token_count=max(len(text.split()), 1), segments=segs
        )


def _probe_nvidia_smi() -> str:
    if not shutil.which("nvidia-smi"):
        return ""
    try:
        res = subprocess.run(
            ["nvidia-smi"],
            capture_output=True,
            text=True,
            timeout=3,
        )
        out = ((res.stdout or "") + "\n" + (res.stderr or "")).strip()
        return out if res.returncode != 0 else ""
    except Exception as exc:
        return str(exc)


def diagnose_cuda_unavailable(
    torch_version: str,
    torch_cuda_version: str | None,
    nvidia_smi_error: str | None = None,
) -> str:
    """Build an actionable fail-fast error instead of silently downgrading to slow CPU."""
    smi_err = _probe_nvidia_smi() if nvidia_smi_error is None else nvidia_smi_error
    if "driver/library version mismatch" in smi_err.lower():
        return (
            "NVIDIA CUDA is unavailable: NVML Driver/library version mismatch "
            "(usually caused by an Ubuntu NVIDIA driver package upgrade before rebooting). "
            "Run 'sudo reboot' so the kernel module matches the installed NVIDIA library, "
            "or set VOXT_CUDA_ALLOW_CPU=1 to explicitly allow slow CPU inference."
        )
    if not torch_cuda_version:
        return (
            f"NVIDIA CUDA is unavailable: active PyTorch ({torch_version}, {sys.executable}) "
            "is a CPU-only build without CUDA support. Re-run 'voxt-setup-cuda' (without --cpu) "
            "to install CUDA wheels, or set VOXT_CUDA_ALLOW_CPU=1 to explicitly allow slow CPU inference."
        )
    if smi_err:
        first_line = smi_err.splitlines()[0].strip()
        return (
            f"NVIDIA CUDA is unavailable (nvidia-smi failed: {first_line}). "
            "Check your NVIDIA driver or reboot, or set VOXT_CUDA_ALLOW_CPU=1 to explicitly allow slow CPU inference."
        )
    return (
        f"NVIDIA CUDA is unavailable (torch={torch_version}, torch.version.cuda={torch_cuda_version}). "
        "Refusing to silently downgrade large speech model inference to slow CPU float32. "
        "Verify 'nvidia-smi' works, configure VOXT_CUDA_BACKEND_URL for an external sglang-omni server, "
        "or set VOXT_CUDA_ALLOW_CPU=1 to explicitly opt into CPU inference."
    )


class TorchCudaBackend(SpeechBackend):
    """Loads Silero VAD, Qwen3-ASR, MOSS-Transcribe-Diarize, or Whisper on CUDA (or CPU fallback)."""

    def __init__(self, model_name: str, model_kind: str) -> None:
        super().__init__(model_name, model_kind)
        try:
            import torch  # type: ignore
        except ModuleNotFoundError as exc:
            raise RuntimeError(
                "PyTorch (torch) is not installed in the active Python environment "
                f"({sys.executable}). Run 'voxt-setup-cuda' in a terminal to install "
                "Voxt's isolated CUDA speech runtime (~/.local/share/voxt/cuda-venv), "
                "or set VOXT_CUDA_PYTHON=/path/to/python, "
                "or set VOXT_CUDA_BACKEND_URL=http://127.0.0.1:8000 for an existing sglang-omni server."
            ) from exc

        self._torch = torch
        if torch.cuda.is_available():
            self._device = "cuda:0"
            bf16_ok = getattr(torch.cuda, "is_bf16_supported", lambda: False)()
            self._dtype = torch.bfloat16 if bf16_ok else torch.float16
        else:
            allow_cpu = os.environ.get("VOXT_CUDA_ALLOW_CPU", "").strip().lower() in ("1", "true", "yes")
            if model_kind != "silero_vad" and not allow_cpu:
                raise RuntimeError(
                    diagnose_cuda_unavailable(
                        getattr(torch, "__version__", "unknown"),
                        getattr(getattr(torch, "version", None), "cuda", None),
                    )
                )
            self._device = "cpu"
            self._dtype = torch.float32
            print(
                f"voxt_cuda_server: running {model_kind} on CPU float32 (VOXT_CUDA_ALLOW_CPU={allow_cpu})",
                file=sys.stderr,
                flush=True,
            )

        self._vad_model = None
        self._asr_pipe = None
        self._qwen_model = None
        self._moss_model = None
        self._moss_processor = None

        revision = resolve_cuda_revision(model_name)
        rev_kwargs: dict[str, Any] = {"revision": revision} if revision else {}
        trust_rc = should_trust_remote_code(model_kind)

        if model_kind == "silero_vad":
            try:
                from silero_vad import load_silero_vad  # type: ignore

                self._vad_model = load_silero_vad().to(self._device)
            except Exception:
                self._vad_model = None
        elif model_kind == "qwen3_asr":
            try:
                from qwen_asr import Qwen3ASRModel  # type: ignore
            except ModuleNotFoundError as exc:
                raise RuntimeError(
                    "qwen-asr package is required for Qwen3-ASR models "
                    f"(python: {sys.executable}). Run 'voxt-setup-cuda' or 'pip install -U qwen-asr'."
                ) from exc
            self._qwen_model = Qwen3ASRModel.from_pretrained(
                model_name,
                dtype=self._dtype,
                device_map=self._device,
                max_inference_batch_size=8,
                max_new_tokens=512,
                **rev_kwargs,
            )
        elif model_kind == "moss_transcribe_diarize":
            try:
                from transformers import AutoModelForCausalLM, AutoProcessor  # type: ignore
            except ModuleNotFoundError as exc:
                raise RuntimeError(
                    "transformers package is required for MOSS-Transcribe-Diarize "
                    f"(python: {sys.executable}). Run 'voxt-setup-cuda' or 'pip install -U transformers soundfile'."
                ) from exc
            self._moss_processor = AutoProcessor.from_pretrained(
                model_name,
                trust_remote_code=trust_rc,
                **rev_kwargs,
            )
            self._moss_model = (
                AutoModelForCausalLM.from_pretrained(
                    model_name,
                    trust_remote_code=trust_rc,
                    dtype=self._dtype,
                    attn_implementation="sdpa",
                    **rev_kwargs,
                )
                .to(self._device)
                .eval()
            )
        else:
            try:
                from transformers import pipeline  # type: ignore
            except ModuleNotFoundError as exc:
                raise RuntimeError(
                    "transformers package is required for local speech models "
                    f"(python: {sys.executable}). Run 'voxt-setup-cuda' or 'pip install -U transformers soundfile'."
                ) from exc

            # Built-in transformers architectures (e.g. Whisper) run with trust_remote_code=False
            # by default to avoid executing unreviewed remote Python code.
            try:
                self._asr_pipe = pipeline(
                    "automatic-speech-recognition",
                    model=model_name,
                    device=self._device,
                    dtype=self._dtype,
                    trust_remote_code=trust_rc,
                    **rev_kwargs,
                )
            except TypeError:
                self._asr_pipe = pipeline(
                    "automatic-speech-recognition",
                    model=model_name,
                    device=self._device,
                    torch_dtype=self._dtype,
                    trust_remote_code=trust_rc,
                    **rev_kwargs,
                )
        print(
            f"voxt_cuda_server: model ready kind={model_kind} model={model_name} "
            f"device={self._device} dtype={self._dtype}",
            file=sys.stderr,
            flush=True,
        )

    def _transcribe_moss(self, wav_path: str, language: str, prompt: str) -> TranscriptionResult:
        try:
            from moss_transcribe_diarize import parse_transcript  # type: ignore
            from moss_transcribe_diarize.inference_utils import (  # type: ignore
                build_transcription_messages,
                generate_transcription,
            )

            messages = build_transcription_messages(wav_path)
            result = generate_transcription(
                self._moss_model,
                self._moss_processor,
                messages,
                max_new_tokens=4096,
                do_sample=False,
                device=self._torch.device(self._device),
                dtype=self._dtype,
            )
            raw = (result.get("text") or "").strip() if isinstance(result, dict) else str(result)
            parsed = list(parse_transcript(raw))
            if parsed:
                segs = [
                    {
                        "start": float(seg.start),
                        "end": float(seg.end),
                        "speaker": str(seg.speaker),
                        "text": str(seg.text).strip(),
                    }
                    for seg in parsed
                    if str(seg.text).strip()
                ]
                text = "\n".join(s["text"] for s in segs)
                return TranscriptionResult(
                    text=text,
                    language=language or "Chinese",
                    token_count=max(len(text.split()), 1),
                    segments=segs or None,
                )
            text, segs = parse_moss_segments(raw)
            return TranscriptionResult(
                text=text,
                language=language or "Chinese",
                token_count=max(len(text.split()), 1),
                segments=segs,
            )
        except ModuleNotFoundError:
            pass

        import numpy as np  # type: ignore
        import wave

        with wave.open(wav_path, "rb") as wf:
            sr = wf.getframerate()
            nch = wf.getnchannels()
            raw_pcm = wf.readframes(wf.getnframes())
        audio = np.frombuffer(raw_pcm, dtype=np.int16).astype(np.float32) / 32768.0
        if nch > 1:
            audio = audio.reshape(-1, nch).mean(axis=1)

        default_prompt = (
            "请将音频转写为文本，每一段需以起始时间戳和说话人编号（[S01]、[S02]、[S03]…）开头，"
            "正文为对应的语音内容，并在段末标注结束时间戳，以清晰标明该段语音范围。"
        )
        if prompt:
            default_prompt = f"{default_prompt}热词提示：{prompt}"
        messages = [
            {
                "role": "user",
                "content": [
                    {"type": "audio", "audio": wav_path},
                    {"type": "text", "text": default_prompt},
                ],
            }
        ]
        rendered = self._moss_processor.apply_chat_template(
            messages, tokenize=False, add_generation_prompt=True
        )
        inputs = self._moss_processor(
            text=[rendered], audio=[audio], sampling_rate=sr, return_tensors="pt"
        )
        inputs = {
            k: (v.to(self._device, dtype=self._dtype) if hasattr(v, "is_floating_point") and v.is_floating_point() else v.to(self._device))
            for k, v in inputs.items()
            if hasattr(v, "to")
        }
        input_len = inputs["input_ids"].shape[-1] if "input_ids" in inputs else 0
        with self._torch.no_grad():
            out_ids = self._moss_model.generate(**inputs, max_new_tokens=4096, do_sample=False)
        gen_ids = out_ids[:, input_len:] if input_len else out_ids
        raw = self._moss_processor.batch_decode(gen_ids, skip_special_tokens=True)[0].strip()
        text, segs = parse_moss_segments(raw)
        return TranscriptionResult(
            text=text,
            language=language or "Chinese",
            token_count=max(len(text.split()), 1),
            segments=segs,
        )

    def transcribe_wav(
        self, wav_bytes: bytes, language: str = "", prompt: str = ""
    ) -> TranscriptionResult:
        with tempfile.NamedTemporaryFile(suffix=".wav", delete=True) as tmp:
            tmp.write(wav_bytes)
            tmp.flush()
            if self._qwen_model is not None:
                results = self._qwen_model.transcribe(
                    audio=tmp.name,
                    language=language or None,
                )
                first = results[0] if results else None
                text = (getattr(first, "text", "") or "").strip() if first is not None else ""
                lang = (getattr(first, "language", "") or language or "Chinese").strip()
                return TranscriptionResult(
                    text=text,
                    language=lang,
                    token_count=max(len(text.split()), 1),
                )
            if self._moss_model is not None and self._moss_processor is not None:
                return self._transcribe_moss(tmp.name, language, prompt)
            kwargs: dict[str, Any] = {}
            if language:
                kwargs["generate_kwargs"] = {"language": language}
            res = self._asr_pipe(tmp.name, **kwargs)
        text = (res.get("text") or "").strip() if isinstance(res, dict) else str(res)
        return TranscriptionResult(
            text=text,
            language=language or "Chinese",
            token_count=max(len(text.split()), 1),
        )

    def vad_stream_prob(self, float32_chunk: bytes) -> float:
        if self._vad_model is None:
            return super().vad_stream_prob(float32_chunk)
        n = len(float32_chunk) // 4
        if n == 0:
            return 0.0
        samples = struct.unpack(f"<{n}f", float32_chunk[: n * 4])
        tensor = self._torch.tensor(samples, dtype=self._torch.float32, device=self._device)
        with self._torch.no_grad():
            prob = float(self._vad_model(tensor, 16000).item())
        return prob


def build_backend(backend_name: str, model_dir: str, model_kind: str, backend_url: str) -> SpeechBackend:
    model_id = resolve_cuda_model_id(model_dir, model_kind)
    url = backend_url or os.environ.get("VOXT_CUDA_BACKEND_URL", "").strip()
    mode = (backend_name or os.environ.get("VOXT_CUDA_BACKEND", "auto")).strip().lower()

    if mode == "mock":
        return MockBackend(model_id, model_kind)
    if mode == "sglang-proxy" or (mode == "auto" and url):
        if not url:
            raise RuntimeError("sglang-proxy backend requires --backend-url or VOXT_CUDA_BACKEND_URL")
        return SGLangOmniProxyBackend(model_id, model_kind, url)
    if mode in ("hf-cuda", "auto"):
        if model_kind == "silero_vad":
            try:
                return TorchCudaBackend(model_id, model_kind)
            except Exception as exc:
                print(
                    f"voxt_cuda_server: silero_vad using built-in RMS fallback ({exc})",
                    file=sys.stderr,
                    flush=True,
                )
                return SileroFallbackVADBackend(model_id, model_kind)
        return TorchCudaBackend(model_id, model_kind)
    raise ValueError(f"unknown backend {mode!r}")


# ---- Pure stdlib asyncio HTTP + WebSocket server (zero mandatory extra deps) ----

def _pcm16_to_wav(pcm: bytes, sample_rate: int = 16000) -> bytes:
    byte_rate = sample_rate * 2
    header = struct.pack(
        "<4sI4s4sIHHIIHH4sI",
        b"RIFF", 36 + len(pcm), b"WAVE", b"fmt ", 16, 1, 1,
        sample_rate, byte_rate, 2, 16, b"data", len(pcm),
    )
    return header + pcm


def _parse_multipart(content_type: str, body: bytes) -> tuple[dict[str, str], bytes]:
    boundary_key = "boundary="
    idx = content_type.find(boundary_key)
    if idx < 0:
        return {}, b""
    boundary = content_type[idx + len(boundary_key) :].strip().strip('"').encode()
    delim = b"--" + boundary
    fields: dict[str, str] = {}
    file_bytes = b""
    for part in body.split(delim):
        if not part or part in (b"--", b"--\r\n", b"\r\n"):
            continue
        sep = part.find(b"\r\n\r\n")
        if sep < 0:
            continue
        hdr = part[:sep].decode("utf-8", errors="replace")
        val = part[sep + 4 :]
        if val.endswith(b"\r\n"):
            val = val[:-2]
        name = ""
        for token in hdr.split(";"):
            token = token.strip()
            if token.startswith('name="'):
                name = token[6:].split('"', 1)[0]
                break
        if name == "file":
            file_bytes = val
        elif name:
            fields[name] = val.decode("utf-8", errors="replace")
    return fields, file_bytes


async def _ws_read_frame(reader: asyncio.StreamReader) -> tuple[int, bytes] | None:
    try:
        hdr = await reader.readexactly(2)
    except asyncio.IncompleteReadError:
        return None
    opcode = hdr[0] & 0x0F
    masked = bool(hdr[1] & 0x80)
    length = hdr[1] & 0x7F
    if length == 126:
        length = struct.unpack("!H", await reader.readexactly(2))[0]
    elif length == 127:
        length = struct.unpack("!Q", await reader.readexactly(8))[0]
    mask_key = await reader.readexactly(4) if masked else b""
    payload = bytearray(await reader.readexactly(length))
    if masked:
        for i in range(length):
            payload[i] ^= mask_key[i & 3]
    return opcode, bytes(payload)


def _ws_encode_frame(opcode: int, payload: bytes) -> bytes:
    n = len(payload)
    if n < 126:
        header = bytes([0x80 | opcode, n])
    elif n < 65536:
        header = struct.pack("!BBH", 0x80 | opcode, 126, n)
    else:
        header = struct.pack("!BBQ", 0x80 | opcode, 127, n)
    return header + payload


async def _ws_handshake(headers: dict[str, str], writer: asyncio.StreamWriter) -> bool:
    import hashlib

    key = headers.get("sec-websocket-key", "")
    if not key:
        return False
    accept = base64.b64encode(
        hashlib.sha1((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest()
    ).decode()
    resp = (
        "HTTP/1.1 101 Switching Protocols\r\n"
        "Upgrade: websocket\r\n"
        "Connection: Upgrade\r\n"
        f"Sec-WebSocket-Accept: {accept}\r\n\r\n"
    )
    writer.write(resp.encode())
    await writer.drain()
    return True


async def _handle_vad_ws(
    backend: SpeechBackend, reader: asyncio.StreamReader, writer: asyncio.StreamWriter
) -> None:
    while True:
        frame = await _ws_read_frame(reader)
        if frame is None:
            return
        opcode, payload = frame
        if opcode == 8:  # close
            writer.write(_ws_encode_frame(8, b""))
            await writer.drain()
            return
        if opcode == 9:  # ping
            writer.write(_ws_encode_frame(10, payload))
            await writer.drain()
            continue
        if opcode in (1, 2):
            prob = backend.vad_stream_prob(payload)
            msg = json.dumps({"probability": prob}).encode()
            writer.write(_ws_encode_frame(1, msg))
            await writer.drain()


async def _handle_realtime_ws(
    backend: SpeechBackend, reader: asyncio.StreamReader, writer: asyncio.StreamWriter
) -> None:
    idx = 0

    async def send_json(obj: dict[str, Any]) -> None:
        nonlocal idx
        idx += 1
        obj["event_index"] = idx
        writer.write(_ws_encode_frame(1, json.dumps(obj).encode()))
        await writer.drain()

    audio_buf = bytearray()
    language = ""
    prompt = ""
    next_partial_samples = 1600

    while True:
        frame = await _ws_read_frame(reader)
        if frame is None:
            return
        opcode, payload = frame
        if opcode == 8:
            writer.write(_ws_encode_frame(8, b""))
            await writer.drain()
            return
        if opcode == 9:
            writer.write(_ws_encode_frame(10, payload))
            await writer.drain()
            continue
        if opcode != 1:
            continue
        ev = json.loads(payload.decode("utf-8"))
        etype = ev.get("type", "")
        if etype == "session.update":
            sess = ev.get("session") or {}
            language = sess.get("language") or language
            prompt = sess.get("prompt") or prompt
            await send_json({"type": "transcription_session.updated", "session_id": "cuda-live"})
        elif etype == "input_audio_buffer.append":
            pcm = base64.b64decode(ev.get("audio", ""))
            audio_buf.extend(pcm)
            samples = len(audio_buf) // 2
            if samples >= next_partial_samples:
                next_partial_samples = samples + 16000
                try:
                    res = await asyncio.to_thread(
                        backend.transcribe_preview,
                        _pcm16_to_wav(bytes(audio_buf)),
                        language,
                        prompt,
                    )
                    if res is not None:
                        await send_json(
                            {
                                "type": "transcription.segment",
                                "segment_id": 0,
                                "text": res.text,
                                "is_final": False,
                            }
                        )
                except Exception as exc:
                    traceback.print_exc(file=sys.stderr)
                    sys.stderr.flush()
                    await send_json(
                        {
                            "type": "error",
                            "error": {
                                "type": "server_error",
                                "code": "preview_failed",
                                "message": str(exc),
                            },
                        }
                    )
        elif etype == "input_audio_buffer.commit":
            try:
                res = await asyncio.to_thread(
                    backend.transcribe_final, _pcm16_to_wav(bytes(audio_buf)), language, prompt
                )
                await send_json(
                    {"type": "transcription.segment", "segment_id": 0, "text": res.text, "is_final": True}
                )
            except Exception as exc:
                traceback.print_exc(file=sys.stderr)
                sys.stderr.flush()
                await send_json(
                    {
                        "type": "error",
                        "error": {
                            "type": "server_error",
                            "code": "transcription_failed",
                            "message": str(exc),
                        },
                    }
                )
        elif etype == "transcription.done":
            try:
                res = await asyncio.to_thread(
                    backend.transcribe_final, _pcm16_to_wav(bytes(audio_buf)), language, prompt
                )
                await send_json({"type": "transcription.completed", "text": res.text})
            except Exception as exc:
                traceback.print_exc(file=sys.stderr)
                sys.stderr.flush()
                await send_json(
                    {
                        "type": "error",
                        "error": {
                            "type": "server_error",
                            "code": "transcription_failed",
                            "message": str(exc),
                        },
                    }
                )
            return


async def _send_http_json(writer: asyncio.StreamWriter, status: int, obj: Any) -> None:
    body = json.dumps(obj).encode("utf-8")
    reason = "OK" if status == 200 else "Error"
    resp = (
        f"HTTP/1.1 {status} {reason}\r\n"
        f"Content-Type: application/json\r\n"
        f"Content-Length: {len(body)}\r\n"
        "Connection: close\r\n\r\n"
    ).encode() + body
    writer.write(resp)
    await writer.drain()


async def _read_http_body(reader: asyncio.StreamReader, headers: dict[str, str]) -> bytes:
    if "chunked" in headers.get("transfer-encoding", "").lower():
        chunks = bytearray()
        while True:
            size_line = await reader.readline()
            if not size_line:
                break
            size_str = size_line.decode("ascii", errors="replace").split(";", 1)[0].strip()
            if not size_str:
                break
            n = int(size_str, 16)
            if n == 0:
                # Consume trailing CRLF/trailers.
                while True:
                    trailer = await reader.readline()
                    if not trailer or trailer in (b"\r\n", b"\n"):
                        break
                break
            chunks.extend(await reader.readexactly(n))
            await reader.readexactly(2)  # trailing CRLF
        return bytes(chunks)
    content_len = int(headers.get("content-length", "0"))
    return await reader.readexactly(content_len) if content_len > 0 else b""


async def _handle_client(
    backend: SpeechBackend, reader: asyncio.StreamReader, writer: asyncio.StreamWriter
) -> None:
    try:
        req_line = await reader.readline()
        if not req_line:
            return
        parts = req_line.decode("utf-8", errors="replace").strip().split()
        if len(parts) < 2:
            return
        method, raw_path = parts[0], parts[1]
        path = raw_path.split("?", 1)[0]

        headers: dict[str, str] = {}
        while True:
            line = await reader.readline()
            if not line or line in (b"\r\n", b"\n"):
                break
            k, _, v = line.decode("utf-8", errors="replace").partition(":")
            headers[k.strip().lower()] = v.strip()

        if headers.get("upgrade", "").lower() == "websocket":
            if not await _ws_handshake(headers, writer):
                return
            if path == "/v1/vad/stream":
                await _handle_vad_ws(backend, reader, writer)
            elif path == "/v1/realtime":
                await _handle_realtime_ws(backend, reader, writer)
            return

        body = await _read_http_body(reader, headers)

        if method == "GET" and path == "/health":
            await _send_http_json(
                writer, 200, {"status": "healthy", "running": True, "model": backend.model_name}
            )
            return

        if method == "POST" and path == "/v1/vad/speech_timestamps":
            fields, wav = _parse_multipart(headers.get("content-type", ""), body)
            thresh = float(fields.get("threshold", "0.5") or "0.5")
            ts = await asyncio.to_thread(backend.vad_timestamps, wav, thresh)
            await _send_http_json(writer, 200, {"sample_rate": 16000, "timestamps": ts})
            return

        if method == "POST" and path == "/v1/audio/transcriptions":
            fields, wav = _parse_multipart(headers.get("content-type", ""), body)
            writer.write(
                b"HTTP/1.1 200 OK\r\n"
                b"Content-Type: text/event-stream\r\n"
                b"Cache-Control: no-cache\r\n"
                b"Connection: close\r\n\r\n"
            )
            await writer.drain()

            t_req = time.monotonic()
            task = asyncio.create_task(
                asyncio.to_thread(
                    backend.transcribe_final, wav, fields.get("language", ""), fields.get("prompt", "")
                )
            )
            while not task.done():
                writer.write(b":\n\n")
                await writer.drain()
                await asyncio.sleep(0.25)

            try:
                res = await task
            except Exception as exc:
                traceback.print_exc(file=sys.stderr)
                sys.stderr.flush()
                err_payload = {
                    "type": "error",
                    "error": {
                        "type": "server_error",
                        "code": "transcription_failed",
                        "message": str(exc),
                    },
                }
                writer.write(
                    f"data: {json.dumps(err_payload)}\n\ndata: [DONE]\n\n".encode("utf-8")
                )
                await writer.drain()
                return

            print(
                f"voxt_cuda_server: final ok kind={backend.model_kind} chars={len(res.text)} "
                f"elapsed={time.monotonic() - t_req:.2f}s",
                file=sys.stderr,
                flush=True,
            )
            done_payload: dict[str, Any] = {
                "type": "transcript.text.done",
                "text": res.text,
                "generation_metadata": {
                    "generated_token_count": res.token_count,
                    "language": res.language,
                    "finish_reason": res.finish_reason,
                },
            }
            if res.segments is not None:
                done_payload["segments"] = res.segments
            writer.write(f"data: {json.dumps(done_payload)}\n\ndata: [DONE]\n\n".encode("utf-8"))
            await writer.drain()
            return

        await _send_http_json(writer, 404, {"detail": f"not found: {path}"})
    except Exception:
        traceback.print_exc(file=sys.stderr)
        sys.stderr.flush()
    finally:
        try:
            writer.close()
            await writer.wait_closed()
        except Exception:
            pass


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    p = argparse.ArgumentParser(description="Voxt Linux CUDA speech & VAD server")
    p.add_argument("--supervised", action="store_true")
    p.add_argument("--host", default="127.0.0.1")
    p.add_argument("--port", type=int, default=0)
    p.add_argument("--model-directory", required=True)
    p.add_argument("--model-kind", default="qwen3_asr")
    p.add_argument("--startup-timeout-s", type=float, default=180.0)
    p.add_argument("--first-decode-ms", type=int, default=200)
    p.add_argument("--decode-interval-ms", type=int, default=500)
    p.add_argument("--max-segment-seconds", type=float, default=30.0)
    p.add_argument("--cache-limit-mb", type=int, default=-1)
    p.add_argument("--draft-model-path", default="")
    p.add_argument("--draft-bits", type=int, default=8)
    p.add_argument("--backend", default="")
    p.add_argument("--backend-url", default="")
    return p.parse_args(argv)


async def run_server(args: argparse.Namespace) -> int:
    t0 = time.monotonic()
    try:
        backend = build_backend(args.backend, args.model_directory, args.model_kind, args.backend_url)
    except Exception as exc:
        print(json.dumps({"event": "failed", "reason": str(exc)}), flush=True)
        return 1

    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    sock.bind((args.host, args.port))
    bound_port = sock.getsockname()[1]

    srv = await asyncio.start_server(
        lambda r, w: _handle_client(backend, r, w), sock=sock
    )

    ready = {
        "event": "ready",
        "host": args.host,
        "port": bound_port,
        "model_name": backend.model_name,
        "server_pid": os.getpid(),
        "startup_s": round(time.monotonic() - t0, 3),
    }
    print(json.dumps(ready), flush=True)

    stop_event = asyncio.Event()
    loop = asyncio.get_running_loop()

    def watch_stdin() -> None:
        try:
            for line in sys.stdin:
                if '"shutdown"' in line:
                    break
        except Exception:
            pass
        loop.call_soon_threadsafe(stop_event.set)

    if args.supervised:
        threading.Thread(target=watch_stdin, daemon=True).start()

    try:
        await stop_event.wait()
    finally:
        srv.close()
        await srv.wait_closed()
        if args.supervised:
            print(json.dumps({"event": "stopped"}), flush=True)
    return 0


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv)
    return asyncio.run(run_server(args))


if __name__ == "__main__":
    raise SystemExit(main())
