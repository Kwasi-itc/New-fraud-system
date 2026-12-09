"""Anomaly trainer: trains isolation-forest models for the decision engine.

Contract: backend/decision-engine-service/README.md, "Trainer contract" and
"Trainer protocol". The artifact format is tree_ensemble v1
(backend/decision-engine-service/internal/domain/anomaly/schema).
"""

__version__ = "1.0.0"
SERVICE_NAME = "anomaly-trainer"
