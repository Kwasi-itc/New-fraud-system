# Clear review output and transaction evidence

The reviewer receives both the tenant's data model and saved transaction samples.
They serve different purposes:

- `contract.model` tells it which fields, types and relationships rules can use.
- `decisions[].fields` contains selected values from the request saved when a
  transaction was evaluated, alongside its recorded outcome and score.
- `ingestion_examples[].fields` contains selected values saved when transactions
  were received or updated. An update can be partial; it is not automatically
  linked to a decision.

The worker also supplies active rules, historical definitions, rule results,
hourly summaries and previous review feedback. It uses bounded samples, not every
transaction body. The default budget is 120 decision samples (up to 30 per
outcome) and 120 received transaction samples, within the configured byte budget.
Sampling is based on saved record time, including the configured overlap.

Only fields explicitly enabled in `evidence_fields` are exported. The example
config enables `amount` and `currency`. To assess customer, recipient or time
patterns, enable the actual matching fields from your tenant's data model. A
field's presence in the schema does not mean its values were supplied. The
reviewer must say when missing details prevent a conclusion.

For new runs, `coverage.transaction_samples` reports each sampled object type,
the number of decision/received samples with exported fields, and the field names
actually available. AI Assist shows this under **Transaction details reviewed**.
These counts are samples, not unique transaction totals. A field listed as
available may still contain a null value. Oversized request bodies are omitted
and remain marked as omitted in their evidence records.

## What customers should read

New reviews use short sentences and ordinary words. A finding should say what
happened, why it matters and what to check next. Each evidence explanation should
be one short sentence, with the saved transaction details available to inspect.
Important uncertainty must remain visible; brevity is not a reason to invent a
fact, hide a limitation or omit a score justification.

A proposal's `rationale` explains the addition or change and why it helps.
`expected_impact` explains its practical effect. Each changed rule's `description`
explains what it will check. Unchanged rule descriptions are preserved.

For example, where supported by the actual formula and evidence:

> Only count transactions up to the one being checked. Later transactions should
> not affect an earlier decision. Keep the existing points and review limits.

AI Assist starts the proposal page with **What will change**. It lists new
or updated rules, current/proposed descriptions when different, score changes or
preserved points, unchanged rule counts and action limits. The backend's saved
comparison determines these labels. For older proposals without a comparison,
the UI uses the neutral label “Proposed rule”. The side-by-side formulas remain
available under **View technical rule details** in **Proposed rule change**.

The response remains schema version 4. Existing evidence, score and backend rule
validation still applies. These language instructions guide future reviews;
existing saved responses are not rewritten. No character limit rejects an
otherwise valid proposal merely because an important explanation is longer.

After deploying a rebuilt reviewer and frontend, start a new review to see the
new writing style and field-coverage summary. Previously stored results retain
their original wording.
