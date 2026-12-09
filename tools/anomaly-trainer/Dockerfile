# Build context: tools/anomaly-trainer (see docker-compose.anomaly-trainer.yml).
FROM python:3.13-slim-bookworm
ENV PATH="/opt/venv/bin:${PATH}" PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
RUN python3 -m venv /opt/venv
WORKDIR /app/anomaly-trainer
COPY requirements.txt ./
RUN pip install --no-cache-dir -r requirements.txt
COPY anomaly_trainer ./anomaly_trainer
COPY service.example.json ./service.example.json
RUN groupadd --gid 65532 fraud && useradd --uid 65532 --gid 65532 --create-home fraud
USER 65532:65532
ENTRYPOINT ["python", "-u", "-m", "anomaly_trainer"]
