package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

type TenantDataWriter struct {
	db          txExecutor
	rollupCache *RollupDefinitionCache
	deltaBuf    *[]ingestion.RollupDelta
	seenCache   *SeenValueDefinitionCache
	seenBuf     *[]ingestion.SeenValueSighting
	// createdBuf collects records created in tables with profile-purpose
	// rollups or active seen-value sets; the transaction owner checks them
	// against active period training exclusions before writing deltas
	// (queueRollupCapture).
	createdBuf *[]capturedCreatedRecord
}

func NewTenantDataWriter(db txExecutor) TenantDataWriter {
	return TenantDataWriter{db: db}
}

func NewTenantDataWriterWithRollups(db txExecutor, cache *RollupDefinitionCache, deltaBuf *[]ingestion.RollupDelta) TenantDataWriter {
	return TenantDataWriter{
		db:          db,
		rollupCache: cache,
		deltaBuf:    deltaBuf,
	}
}

// WithSeenValues enables seen-value capture. Sightings are appended to buf and
// written by the transaction owner in one statement before commit.
func (w TenantDataWriter) WithSeenValues(cache *SeenValueDefinitionCache, buf *[]ingestion.SeenValueSighting) TenantDataWriter {
	w.seenCache = cache
	w.seenBuf = buf
	return w
}

// withCreatedRecords enables collection of created records for training
// exclusion checks at flush time. Without it, a buffered writer cannot report
// created records and its owner must not write profile deltas.
func (w TenantDataWriter) withCreatedRecords(buf *[]capturedCreatedRecord) TenantDataWriter {
	w.createdBuf = buf
	return w
}

// captureSource identifies the record a write touched.
type captureSource struct {
	tenantID, schemaName, tableName, lookupField, objectID string
}

// captureDefs are the definitions whose fields must be returned by the write.
type captureDefs struct {
	rollups []ingestion.RollupDefinition
	seen    []ingestion.SeenValueDefinition
}

func (c captureDefs) empty() bool { return len(c.rollups) == 0 && len(c.seen) == 0 }

func (w TenantDataWriter) UpsertRecord(ctx context.Context, model ingestion.PublishedDataModel, objectType string, record map[string]any, mode ingestion.Mode, now time.Time) (string, error) {
	table, ok := model.Tables[objectType]
	if !ok {
		return "", fmt.Errorf("object type %s is not available for ingestion", objectType)
	}

	var defs captureDefs
	if w.rollupCache != nil {
		var err error
		defs.rollups, err = w.rollupCache.GetActiveForTable(ctx, w.db, model.TenantID.String(), table.Name)
		if err != nil {
			return "", err
		}
	}
	if w.seenCache != nil {
		var err error
		defs.seen, err = w.seenCache.GetActiveForTable(ctx, w.db, model.TenantID.String(), table.Name)
		if err != nil {
			return "", err
		}
	}

	objectID, _ := record[model.RecordLookupField].(string)
	schemaName := schemaNameForModel(model)
	src := captureSource{
		tenantID: model.TenantID.String(), schemaName: schemaName, tableName: table.Name,
		lookupField: model.RecordLookupField, objectID: objectID,
	}
	if mode == ingestion.ModePatch {
		captured, err := w.patchRecord(ctx, src, record, now, defs)
		if err == nil {
			if err := w.recordCaptured(ctx, captured); err != nil {
				return "", err
			}
			return "updated", nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}

	columnNames := []string{"id", model.RecordLookupField, "updated_at"}
	values := []any{uuid.New(), objectID, now}

	fieldNames := make([]string, 0, len(record))
	for fieldName := range record {
		if fieldName == model.RecordLookupField {
			continue
		}
		fieldNames = append(fieldNames, fieldName)
	}
	sort.Strings(fieldNames)
	for _, fieldName := range fieldNames {
		columnNames = append(columnNames, fieldName)
		values = append(values, record[fieldName])
	}

	placeholders := make([]string, len(values))
	for i := range values {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
	}
	insertColumns := make([]string, len(columnNames))
	for i, columnName := range columnNames {
		insertColumns[i] = sanitizeIdentifier(columnName)
	}

	watched := collectWatchedFields(defs)
	returningClause := "id"
	if len(watched) > 0 {
		parts := []string{"id"}
		for _, wf := range watched {
			parts = append(parts, watchedSelectExpr("", wf))
		}
		returningClause = strings.Join(parts, ", ")
	}

	query := fmt.Sprintf(`
		INSERT INTO %s (%s)
		VALUES (%s)
		ON CONFLICT (%s) DO NOTHING
		RETURNING %s
	`,
		sanitizeIdentifier(schemaName, table.Name),
		strings.Join(insertColumns, ", "),
		strings.Join(placeholders, ", "),
		sanitizeIdentifier(model.RecordLookupField),
		returningClause,
	)

	var insertedID uuid.UUID
	scanDest := make([]any, 1+len(watched))
	scanDest[0] = &insertedID
	newSnap := make([]watchedFieldHolder, len(watched))
	for i, wf := range watched {
		scanDest[1+i] = newSnap[i].scanTarget(wf.kind)
	}

	err := w.db.QueryRow(ctx, query, values...).Scan(scanDest...)
	if err == nil {
		if !defs.empty() {
			newVals := watchedValuesMap(watched, newSnap)
			captured, err := buildInsertCapture(src, defs, newVals, now)
			if err != nil {
				return "", err
			}
			if err := w.recordCaptured(ctx, captured); err != nil {
				return "", err
			}
		}
		return "created", nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	// A concurrent insert is visible to this next READ COMMITTED statement.
	// UPDATE RETURNING prevents reporting success if the row disappeared.
	captured, err := w.patchRecord(ctx, src, record, now, defs)
	if err != nil {
		return "", err
	}
	if err := w.recordCaptured(ctx, captured); err != nil {
		return "", err
	}
	return "updated", nil
}

// capturedEffects are the derived writes of one record write.
type capturedEffects struct {
	deltas    []ingestion.RollupDelta
	sightings []ingestion.SeenValueSighting
	created   []capturedCreatedRecord
}

// recordCaptured buffers derived writes for the transaction owner, or writes
// them immediately when the writer runs unbuffered inside a transaction.
func (w TenantDataWriter) recordCaptured(ctx context.Context, c capturedEffects) error {
	if len(c.deltas) > 0 || len(c.created) > 0 {
		if w.deltaBuf != nil {
			if len(c.created) > 0 {
				if w.createdBuf == nil {
					return fmt.Errorf("created records in a profiled or seen-value table captured without a training exclusion buffer")
				}
				*w.createdBuf = append(*w.createdBuf, c.created...)
			}
			*w.deltaBuf = append(*w.deltaBuf, c.deltas...)
		} else if tx, ok := w.db.(pgx.Tx); ok {
			// Unbuffered: flush per record. Production writes go through
			// TransactionManager, which buffers and flushes once per
			// transaction in its final pipeline (see queueRollupCapture for
			// the statement and lock order).
			if err := flushRollupCaptureTx(ctx, tx, c.deltas, c.created); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("rollup deltas captured outside a transaction")
		}
	}
	if len(c.sightings) > 0 {
		if w.seenBuf != nil {
			*w.seenBuf = append(*w.seenBuf, c.sightings...)
		} else if tx, ok := w.db.(pgx.Tx); ok {
			if err := upsertSeenValuesTx(ctx, tx, c.sightings); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("seen values captured outside a transaction")
		}
	}
	return nil
}

func (w TenantDataWriter) patchRecord(
	ctx context.Context,
	src captureSource,
	record map[string]any,
	now time.Time,
	defs captureDefs,
) (capturedEffects, error) {
	schemaName, tableName, lookupField, objectID := src.schemaName, src.tableName, src.lookupField, src.objectID
	assignments := []string{fmt.Sprintf("%s = $1", sanitizeIdentifier("updated_at"))}
	values := []any{now}

	fieldNames := make([]string, 0, len(record))
	for fieldName := range record {
		if fieldName == lookupField {
			continue
		}
		fieldNames = append(fieldNames, fieldName)
	}
	sort.Strings(fieldNames)
	for _, fieldName := range fieldNames {
		values = append(values, record[fieldName])
		assignments = append(assignments, fmt.Sprintf("%s = $%d", sanitizeIdentifier(fieldName), len(values)))
	}
	values = append(values, objectID)
	objectIDParam := len(values)
	qualifiedTable := sanitizeIdentifier(schemaName, tableName)
	lookupIdent := sanitizeIdentifier(lookupField)

	watched := collectWatchedFields(defs)
	if len(watched) == 0 {
		query := fmt.Sprintf(`
			UPDATE %s
			SET %s
			WHERE %s = $%d
			RETURNING id
		`,
			qualifiedTable,
			strings.Join(assignments, ", "),
			lookupIdent,
			objectIDParam,
		)
		var id uuid.UUID
		return capturedEffects{}, w.db.QueryRow(ctx, query, values...).Scan(&id)
	}

	oldSelects := make([]string, 1+len(watched))
	oldSelects[0] = "id"
	retSelects := make([]string, 1+len(watched))
	retSelects[0] = "t.id"
	finalSelects := make([]string, 1+2*len(watched))
	finalSelects[0] = "updated.id"
	for i, wf := range watched {
		alias := fmt.Sprintf("f_%d", i)
		oldSelects[1+i] = watchedSelectExpr("", wf) + " AS " + alias
		retSelects[1+i] = watchedSelectExpr("t", wf) + " AS " + alias
		finalSelects[1+i] = "old_row." + alias
		finalSelects[1+len(watched)+i] = "updated." + alias
	}

	query := fmt.Sprintf(`
		WITH old_row AS (
			SELECT %s
			FROM %s
			WHERE %s = $%d
			FOR UPDATE
		), updated AS (
			UPDATE %s AS t
			SET %s
			FROM old_row
			WHERE t.id = old_row.id
			RETURNING %s
		)
		SELECT %s
		FROM updated
		JOIN old_row ON old_row.id = updated.id
	`,
		strings.Join(oldSelects, ", "),
		qualifiedTable,
		lookupIdent,
		objectIDParam,
		qualifiedTable,
		strings.Join(assignments, ", "),
		strings.Join(retSelects, ", "),
		strings.Join(finalSelects, ", "),
	)

	var id uuid.UUID
	oldSnap := make([]watchedFieldHolder, len(watched))
	newSnap := make([]watchedFieldHolder, len(watched))
	scanDest := make([]any, 1+2*len(watched))
	scanDest[0] = &id
	for i, wf := range watched {
		scanDest[1+i] = oldSnap[i].scanTarget(wf.kind)
		scanDest[1+len(watched)+i] = newSnap[i].scanTarget(wf.kind)
	}
	if err := w.db.QueryRow(ctx, query, values...).Scan(scanDest...); err != nil {
		return capturedEffects{}, err
	}

	oldVals := watchedValuesMap(watched, oldSnap)
	newVals := watchedValuesMap(watched, newSnap)
	return buildUpdateCapture(src, defs, oldVals, newVals, now)
}

type watchedFieldKind int

const (
	watchedFieldText watchedFieldKind = iota
	watchedFieldTime
	watchedFieldNumericText
	watchedFieldBin
)

// watchedField is one expression returned by the write: a column projected as
// text, timestamp, exact numeric text, or histogram bin.
type watchedField struct {
	name string
	kind watchedFieldKind
}

type watchedFieldHolder struct {
	text *string
	ts   *time.Time
	bin  *int32
}

func (h *watchedFieldHolder) scanTarget(kind watchedFieldKind) any {
	switch kind {
	case watchedFieldTime:
		return &h.ts
	case watchedFieldBin:
		return &h.bin
	default:
		return &h.text
	}
}

type watchedValues map[watchedField]watchedFieldHolder

func (v watchedValues) text(name string) *string {
	return v[watchedField{name: name, kind: watchedFieldText}].text
}

func (v watchedValues) numeric(name string) *string {
	return v[watchedField{name: name, kind: watchedFieldNumericText}].text
}

func (v watchedValues) ts(name string) *time.Time {
	return v[watchedField{name: name, kind: watchedFieldTime}].ts
}

func (v watchedValues) bin(name string) *int32 {
	return v[watchedField{name: name, kind: watchedFieldBin}].bin
}

func collectWatchedFields(defs captureDefs) []watchedField {
	if defs.empty() {
		return nil
	}
	set := map[watchedField]struct{}{}
	add := func(name string, kind watchedFieldKind) { set[watchedField{name: name, kind: kind}] = struct{}{} }
	for _, def := range defs.rollups {
		add(def.GroupField, watchedFieldText)
		add(def.TimeField, watchedFieldTime)
		if def.PartitionField != "" {
			add(def.PartitionField, watchedFieldText)
		}
		if def.ValueType == ingestion.RollupValueTypeInt || def.ValueType == ingestion.RollupValueTypeFloat {
			add(def.ValueField, watchedFieldNumericText)
			if def.MaintainsHistogram() {
				add(def.ValueField, watchedFieldBin)
			}
		} else {
			add(def.ValueField, watchedFieldText)
		}
	}
	for _, def := range defs.seen {
		add(def.EntityField, watchedFieldText)
		add(def.ValueField, watchedFieldText)
	}
	out := make([]watchedField, 0, len(set))
	for wf := range set {
		out = append(out, wf)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].name != out[j].name {
			return out[i].name < out[j].name
		}
		return out[i].kind < out[j].kind
	})
	return out
}

func watchedSelectExpr(prefix string, wf watchedField) string {
	col := sanitizeIdentifier(wf.name)
	if prefix != "" {
		col = prefix + "." + col
	}
	switch wf.kind {
	case watchedFieldTime:
		return col + "::timestamptz"
	case watchedFieldNumericText:
		return col + "::numeric::text"
	case watchedFieldBin:
		// The SQL bin function is authoritative so capture, backfill and
		// reconcile can never disagree on a bin boundary.
		return "core_ingestion.rollup_histogram_bin_v1(" + col + "::double precision)"
	default:
		return col + "::text"
	}
}

func watchedValuesMap(fields []watchedField, holders []watchedFieldHolder) watchedValues {
	out := make(watchedValues, len(fields))
	for i, wf := range fields {
		out[wf] = holders[i]
	}
	return out
}

func buildInsertCapture(src captureSource, defs captureDefs, newVals watchedValues, now time.Time) (capturedEffects, error) {
	var out capturedEffects
	profiled := false
	for _, def := range defs.rollups {
		profiled = profiled || def.ExcludedFromTraining()
		d, ok, err := buildSignedTupleDelta(src.tenantID, def, newVals, 1)
		if err != nil {
			return capturedEffects{}, err
		}
		if ok {
			out.deltas = append(out.deltas, src.attach(d))
		}
	}
	// Every created record of a profiled table is reported, even when it
	// produced no delta (NULL entity or time): a period exclusion must cover
	// it so a later patch cannot bring it into the profile. Records of a
	// table with an active seen-value set are reported too, so that the
	// training_excluded flag of entity_seen_value_records_v1 is complete for
	// records created inside an active period exclusion (migration 000011).
	if profiled || len(defs.seen) > 0 {
		out.created = append(out.created, capturedCreatedRecord{source: src})
	}
	for _, def := range defs.seen {
		if s, ok := buildSighting(src, def, newVals, now); ok {
			out.sightings = append(out.sightings, s)
		}
	}
	return out, nil
}

func buildUpdateCapture(src captureSource, defs captureDefs, oldVals, newVals watchedValues, now time.Time) (capturedEffects, error) {
	var out capturedEffects
	tenantID := src.tenantID
	for _, def := range defs.rollups {
		if watchedTupleEqual(def, oldVals, newVals) {
			continue
		}
		dOld, ok, err := buildSignedTupleDelta(tenantID, def, oldVals, -1)
		if err != nil {
			return capturedEffects{}, err
		}
		if ok {
			out.deltas = append(out.deltas, src.attach(dOld))
		}
		dNew, ok, err := buildSignedTupleDelta(tenantID, def, newVals, 1)
		if err != nil {
			return capturedEffects{}, err
		}
		if ok {
			out.deltas = append(out.deltas, src.attach(dNew))
		}
	}
	// An update is a sighting only when it changes the (entity, value) pair;
	// updates of unrelated fields are not new uses of the value.
	for _, def := range defs.seen {
		if holderTextEqual(oldVals.text(def.EntityField), newVals.text(def.EntityField)) &&
			holderTextEqual(oldVals.text(def.ValueField), newVals.text(def.ValueField)) {
			continue
		}
		if s, ok := buildSighting(src, def, newVals, now); ok {
			out.sightings = append(out.sightings, s)
		} else {
			// The new pair has a NULL entity or value: the record no longer
			// holds the pair its marker names.
			out.sightings = append(out.sightings, ingestion.SeenValueSighting{
				TenantID: tenantID, DefinitionID: def.ID, ObjectID: src.objectID,
				SeenAt: now.UTC(), PairCleared: true,
			})
		}
	}
	return out, nil
}

func buildSighting(src captureSource, def ingestion.SeenValueDefinition, vals watchedValues, now time.Time) (ingestion.SeenValueSighting, bool) {
	entity := vals.text(def.EntityField)
	value := vals.text(def.ValueField)
	if entity == nil || value == nil {
		return ingestion.SeenValueSighting{}, false
	}
	return ingestion.SeenValueSighting{
		TenantID:       src.tenantID,
		DefinitionID:   def.ID,
		ObjectID:       src.objectID,
		EntityValue:    *entity,
		SeenValue:      *value,
		SeenAt:         now.UTC(),
		CardinalityCap: def.CardinalityCap,
	}, true
}

func rollupValueText(def ingestion.RollupDefinition, vals watchedValues) *string {
	if def.ValueType == ingestion.RollupValueTypeInt || def.ValueType == ingestion.RollupValueTypeFloat {
		return vals.numeric(def.ValueField)
	}
	return vals.text(def.ValueField)
}

func watchedTupleEqual(def ingestion.RollupDefinition, a, b watchedValues) bool {
	if def.PartitionField != "" && !holderTextEqual(a.text(def.PartitionField), b.text(def.PartitionField)) {
		return false
	}
	return holderTextEqual(a.text(def.GroupField), b.text(def.GroupField)) &&
		holderTimeEqual(a.ts(def.TimeField), b.ts(def.TimeField)) &&
		holderTextEqual(rollupValueText(def, a), rollupValueText(def, b))
}

func holderTextEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func holderTimeEqual(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.UTC().Equal(b.UTC())
}

// attach records the source record on a captured delta. The lookup key is
// persisted (rollup_deltas.source_object_id) for chunked backfill
// reconciliation; the table name is not.
func (src captureSource) attach(d ingestion.RollupDelta) ingestion.RollupDelta {
	d.SourceTable = src.tableName
	d.SourceObjectID = src.objectID
	return d
}

// buildSignedTupleDelta emits the signed contribution of one tuple. sign is +1
// for the new image and -1 for the retracted old image; retraction and re-add
// deltas for training exclusions (Phase 2D) use the same shape.
func buildSignedTupleDelta(tenantID string, def ingestion.RollupDefinition, vals watchedValues, sign int64) (ingestion.RollupDelta, bool, error) {
	groupText := vals.text(def.GroupField)
	eventTime := vals.ts(def.TimeField)
	if groupText == nil || eventTime == nil {
		return ingestion.RollupDelta{}, false, nil
	}
	d := ingestion.RollupDelta{
		TenantID:     tenantID,
		DefinitionID: def.ID,
		GroupValue:   *groupText,
		EventTime:    eventTime.UTC(),
		DRows:        sign,
		DValueCount:  0,
		DValueSum:    "0",
		DValueSumSq:  "0",

		ExclusionScoped: def.ExcludedFromTraining(),
	}
	if def.PartitionField != "" {
		if p := vals.text(def.PartitionField); p != nil {
			d.PartitionValue = *p
		}
	}
	valText := rollupValueText(def, vals)
	if valText == nil {
		return d, true, nil
	}
	d.DValueCount = sign
	if def.ValueType != ingestion.RollupValueTypeInt && def.ValueType != ingestion.RollupValueTypeFloat {
		return d, true, nil
	}
	raw := strings.TrimSpace(*valText)
	if raw == "" {
		return d, true, nil
	}
	sq, err := ingestion.SquareDecimalString(raw)
	if err != nil {
		return ingestion.RollupDelta{}, false, fmt.Errorf("rollup value %q of %s: %w", raw, def.ValueField, err)
	}
	d.DValueSum = signedNumeric(raw, sign)
	d.DValueSumSq = signedNumeric(sq, sign)
	if def.MaintainsHistogram() {
		bin := vals.bin(def.ValueField)
		if bin == nil {
			return ingestion.RollupDelta{}, false, fmt.Errorf("histogram bin missing for non-null value of %s", def.ValueField)
		}
		b := *bin
		d.ValueBin = &b
	}
	return d, true, nil
}

func signedNumeric(raw string, sign int64) string {
	if sign >= 0 {
		return raw
	}
	if strings.HasPrefix(raw, "-") {
		return strings.TrimPrefix(raw, "-")
	}
	return "-" + raw
}

func schemaNameForModel(model ingestion.PublishedDataModel) string {
	if model.SchemaName != "" {
		return model.SchemaName
	}
	return tenantSchemaName(model.TenantID)
}

func tenantSchemaName(tenantID uuid.UUID) string {
	return "tenant_" + strings.ReplaceAll(tenantID.String(), "-", "")
}
