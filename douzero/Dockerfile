# 构建阶段：装依赖并下载模型
FROM python:3.14-slim AS builder

WORKDIR /app

# 从官方镜像取 uv 二进制
COPY --from=ghcr.io/astral-sh/uv:latest /uv /usr/local/bin/uv

# 安装依赖到 .venv；只用镜像自带的 python，保证 .venv 在运行阶段的同版本镜像里可用
ENV UV_PYTHON_DOWNLOADS=never
COPY pyproject.toml uv.lock* ./
RUN uv sync --frozen --no-dev

COPY src/ ./src/
COPY server.py .

# 下载 ONNX 模型（用 python urllib，无需 wget/apt）
ARG HF_BASE=https://huggingface.co/palemoky/douzero-baselines/resolve/main/models_onnx/douzero_WP
RUN mkdir -p models && \
    python -c "import urllib.request; base='${HF_BASE}'; [urllib.request.urlretrieve(f'{base}/{p}.onnx', f'models/{p}.onnx') for p in ('landlord','landlord_down','landlord_up')]"

# 运行阶段
FROM python:3.14-slim

# 以非 root 用户运行
RUN useradd --system --uid 10001 --no-create-home douzero

WORKDIR /app

COPY --from=builder /app/.venv /app/.venv
COPY --from=builder /app/src /app/src
COPY --from=builder /app/server.py /app/server.py
COPY --from=builder /app/models /app/models

ENV DOUZERO_MODELS=/app/models
ENV PORT=2021

EXPOSE 2021

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD python -c "import urllib.request; urllib.request.urlopen('http://localhost:2021/health')"

USER douzero

CMD ["/app/.venv/bin/python", "server.py"]
