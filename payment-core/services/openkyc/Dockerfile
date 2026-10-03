# OpenKYC — lean self-hosted KYC verification.
# Single inference engine (onnxruntime); NO paddle, torch, transformers,
# insightface, mediapipe, docling. ~200MB image vs ~4GB before.
FROM python:3.11-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    libgl1 libglib2.0-0 libgomp1 wget unzip \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /srv
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt

# Export ONNX models at build time (frameworks never reach the final image)
COPY scripts/export_models.sh scripts/
RUN sh scripts/export_models.sh

COPY app ./app

EXPOSE 8095
CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8095", "--workers", "2"]
