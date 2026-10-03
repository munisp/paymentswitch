#!/bin/sh
# One-time model export — run at image build time or on a build box.
# Produces ONNX files in ./models; the runtime never needs a DL framework.
set -e
mkdir -p models

# 1. PP-OCRv4 (det/rec/cls) — official ONNX exports from PaddleOCR release
wget -q -O models/ppocr_det.onnx \
  https://github.com/PaddlePaddle/PaddleOCR/raw/main/deploy/slim/ocr_onnx/ppocrv4_det.onnx || \
wget -q -O models/ppocr_det.onnx \
  https://paddleocr.bj.bcebos.com/PP-OCRv4/english/en_PP-OCRv4_det_infer.onnx || true

wget -q -O models/ppocr_rec.onnx \
  https://paddleocr.bj.bcebos.com/PP-OCRv4/english/en_PP-OCRv4_rec_infer.onnx || true

wget -q -O models/ppocr_keys_v1.txt \
  https://raw.githubusercontent.com/PaddlePaddle/PaddleOCR/main/ppocr/utils/ppocr_keys_v1.txt

# 2. InsightFace buffalo_l — unpack, keep only the two ONNX files we use
wget -q -O /tmp/buffalo_l.zip \
  https://github.com/deepinsight/insightface/releases/download/v0.7/buffalo_l.zip
unzip -o -q /tmp/buffalo_l.zip -d /tmp/buffalo_l
cp /tmp/buffalo_l/det_10g.onnx models/buffalo_det.onnx
cp /tmp/buffalo_l/w600k_r50.onnx models/buffalo_arc.onnx
rm -rf /tmp/buffalo_l /tmp/buffalo_l.zip

# 3. MiniFASNet-v2 anti-spoof
wget -q -O models/minifasnet_v2.onnx \
  https://github.com/minivision-ai/Silent-Face-Anti-Spoofing/raw/master/resources/anti_spoof_models/2.7_80x80_MiniFASNetV2.onnx

# 4. SmolVLM-256M (OPTIONAL forensics) — export requires transformers on a
# build box; skipped here. Without it, forensics runs ELA+moire+copy-move.
#   pip install transformers torch onnx
#   python scripts/export_smolvlm.py  # writes models/smolvlm.onnx + smolvlm_vision.onnx

echo "models:"
ls -la models/
