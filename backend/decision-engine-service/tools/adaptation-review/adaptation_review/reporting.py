"""Readable snapshots of committed reviews for comparison with AI Assist."""
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import tempfile


def write_json(path, value):
    """Replace one JSON artifact atomically; temporary files are owner-readable."""
    path = Path(path)
    temporary = None
    try:
        with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=path.parent,
                                         prefix="." + path.name + ".", suffix=".tmp", delete=False) as file:
            temporary = Path(file.name)
            json.dump(value, file, indent=2, ensure_ascii=False, allow_nan=False)
            file.write("\n")
        os.replace(temporary, path)
    finally:
        if temporary is not None:
            temporary.unlink(missing_ok=True)


def export_review(root, tenant_id, run_id, evidence, response, validation, result):
    """Export only after persistence succeeded, using the exact saved response."""
    root = Path(root).resolve()
    files = {name: str(root / filename) for name, filename in (
        ("report", "review-report.json"), ("evidence", "evidence.pretty.json"),
        ("observations", "observations.pretty.json"), ("proposals", "proposals.pretty.json"),
    )}
    result = {**result, "artifact_directory": str(root), "files": files}
    report = {
        "report_version": 1,
        "exported_at": datetime.now(timezone.utc).isoformat(),
        "tenant_id": tenant_id,
        "run_id": run_id,
        "status": result["status"],
        "trigger_source":result.get('trigger_source'),
        "request_id":result.get('request_id'),
        "run_summary": result,
        "input": evidence,
        "output": response,
        "validation": validation,
        "ui_comparison": {
            "observations": [{"run_id": run_id, "observation_id": row["observation_id"]}
                             for row in response.get("observations", [])],
            "proposal_occurrences": result.get("proposal_occurrences", []),
            "notes": [
                "Match the tenant and run ID in AI Assist Run history; observation IDs are scoped to that run.",
                "Input contains bounded samples and allowlisted request fields, not all tenant transactions.",
                "AI Assist lists use previews and filters; open observation and evidence details for complete records.",
                "Duplicate proposals reuse an existing proposal ID/revision; its original saved wording can differ from this run's output.",
                "This is a completion-time snapshot. Later approval, rejection, feedback and draft state are not refreshed here.",
                "Collection-only runs have no model-generated observations/proposals or completed-review UI projection.",
            ],
        },
    }
    write_json(files["evidence"], evidence)
    write_json(files["observations"], response.get("observations", []))
    write_json(files["proposals"], response.get("proposals", []))
    # Write the combined report last so its presence marks a complete export.
    write_json(files["report"], report)
    return result
