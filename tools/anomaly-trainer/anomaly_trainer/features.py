"""Feature set versions and the expansion of logged vectors into model inputs.

The engine logs one value per feature (NULL for missing, categorical and
boolean already encoded). Model inputs are each feature, followed by
"<name>__missing" when its null policy declares a missing indicator
(internal/domain/anomaly/feature.go, Inputs). At scoring time the engine
replaces a missing feature with its null_policy.impute and sets the indicator
to 1 (internal/service/anomaly_runtime.go). Training applies exactly the same
transformation, so the model sees the distribution it will score.
"""
from __future__ import annotations

from dataclasses import dataclass
import math
import re

import numpy as np

MISSING_INDICATOR_SUFFIX = "__missing"
MAX_FEATURES = 64
MAX_INPUTS = 128
_NAME = re.compile(r"^[a-z][a-z0-9_]{0,62}$")
_HASH = re.compile(r"^sha256:[0-9a-f]{64}$")
_KINDS = {"numeric", "boolean", "categorical"}


class ContractError(ValueError):
    """The claimed feature set version does not satisfy the trainer contract."""


@dataclass(frozen=True)
class Input:
    name: str
    feature: int
    indicator: bool
    impute: float


@dataclass(frozen=True)
class FeatureSetVersion:
    id: str
    content_hash: str
    object_type: str
    version: int
    feature_names: tuple[str, ...]
    inputs: tuple[Input, ...]

    @property
    def n_features(self) -> int:
        return len(self.feature_names)

    @property
    def n_inputs(self) -> int:
        return len(self.inputs)

    @property
    def input_names(self) -> list[str]:
        return [i.name for i in self.inputs]


def parse_version(document: dict) -> FeatureSetVersion:
    """Validate the claim response's feature_set_version and expand its inputs.

    The expanded inputs must equal the version's input_names; anything else
    means the engine and the trainer disagree on the contract and training
    would produce an artifact the engine refuses.
    """
    if not isinstance(document, dict):
        raise ContractError("feature_set_version must be an object")
    version_id, content_hash = document.get("id"), document.get("content_hash")
    if not isinstance(version_id, str) or not version_id:
        raise ContractError("feature_set_version.id is required")
    if not isinstance(content_hash, str) or not _HASH.match(content_hash):
        raise ContractError("feature_set_version.content_hash must be sha256:<hex>")
    features = document.get("features")
    if not isinstance(features, list) or not 1 <= len(features) <= MAX_FEATURES:
        raise ContractError(f"feature_set_version.features must list 1 to {MAX_FEATURES} features")
    names: list[str] = []
    inputs: list[Input] = []
    for index, feature in enumerate(features):
        if not isinstance(feature, dict):
            raise ContractError(f"feature {index} must be an object")
        name, kind = feature.get("name"), feature.get("kind")
        if not isinstance(name, str) or not _NAME.match(name) or name.endswith(MISSING_INDICATOR_SUFFIX):
            raise ContractError(f"feature {index} has an invalid name")
        if kind not in _KINDS:
            raise ContractError(f"feature {name!r} has an unknown kind")
        policy = feature.get("null_policy") or {}
        if not isinstance(policy, dict):
            raise ContractError(f"feature {name!r} null_policy must be an object")
        impute = policy.get("impute", 0)
        indicator = policy.get("missing_indicator", False)
        if isinstance(impute, bool) or not isinstance(impute, (int, float)) or not math.isfinite(float(impute)):
            raise ContractError(f"feature {name!r} null_policy.impute must be a finite number")
        if not isinstance(indicator, bool):
            raise ContractError(f"feature {name!r} null_policy.missing_indicator must be a boolean")
        if name in names:
            raise ContractError(f"feature name {name!r} is used twice")
        names.append(name)
        inputs.append(Input(name=name, feature=index, indicator=False, impute=float(impute)))
        if indicator:
            inputs.append(Input(name=name + MISSING_INDICATOR_SUFFIX, feature=index, indicator=True, impute=0.0))
    if len(inputs) > MAX_INPUTS:
        raise ContractError(f"feature set expands to more than {MAX_INPUTS} inputs")
    declared = document.get("input_names")
    if declared != [i.name for i in inputs]:
        raise ContractError("feature_set_version.input_names does not equal the expanded features")
    version = document.get("version", 0)
    return FeatureSetVersion(id=version_id, content_hash=content_hash, object_type=str(document.get("object_type", "")),
                             version=int(version) if isinstance(version, int) else 0,
                             feature_names=tuple(names), inputs=tuple(inputs))


def expand(version: FeatureSetVersion, values: np.ndarray) -> tuple[np.ndarray, np.ndarray]:
    """Map logged feature values (n, n_features; NaN = missing) to model inputs.

    Returns (X, missing): X is (n, n_inputs) float64 with missing features
    imputed and indicators set; missing is (n, n_inputs) bool, True where a
    non-indicator input was missing (what the engine calls a missing input).
    Non-finite logged values count as missing, as the engine encodes them.
    """
    if values.ndim != 2 or values.shape[1] != version.n_features:
        raise ContractError("logged vectors do not have one value per feature")
    feature_missing = ~np.isfinite(values)
    n = values.shape[0]
    # Column-major: scoring gathers one input column per tree node.
    x = np.empty((n, version.n_inputs), dtype=np.float64, order="F")
    missing = np.zeros((n, version.n_inputs), dtype=bool)
    for j, spec in enumerate(version.inputs):
        absent = feature_missing[:, spec.feature]
        if spec.indicator:
            x[:, j] = absent.astype(np.float64)
        else:
            column = values[:, spec.feature]
            x[:, j] = np.where(absent, spec.impute, column)
            missing[:, j] = absent
    return x, missing
