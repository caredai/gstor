package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/vector"
)

// pgvector is the vector engine of the tenant database: one table per
// index in storage_vectors, with halfvec embeddings and an HNSW index.
type pgvector struct {
	v   *view
	ext *vectorExtension
}

// vectorExtension caches the schema of a database's vector extension. Its
// types and operators are qualified with it, since the extension may live
// in a schema outside the search path, such as extensions.
type vectorExtension struct {
	schema atomic.Pointer[string]
}

// prefix returns the qualifier of the extension's types and operator
// classes: the quoted schema and a dot, or "" when the extension is not
// installed, which leaves the statements to fail as they would.
func (p pgvector) prefix(ctx context.Context) (string, error) {
	if s := p.ext.schema.Load(); s != nil {
		return *s, nil
	}
	type row struct {
		Schema string `db:"nspname"`
	}
	r, err := one[row](ctx, p.v, `SELECT n.nspname FROM pg_extension e
		JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'vector'`)
	if err != nil {
		return "", fmt.Errorf("find the vector extension: %w", err)
	}
	if r == nil {
		return "", nil
	}
	s := pgx.Identifier{r.Schema}.Sanitize() + "."
	p.ext.schema.Store(&s)
	return s, nil
}

// operator qualifies a distance operator with prefix.
func operator(prefix, op string) string {
	if prefix == "" {
		return op
	}
	return "OPERATOR(" + prefix + op + ")"
}

var _ core.VectorEngine = pgvector{}

// The HNSW search breadth never drops below this.
const minEfSearch = 40

func (pgvector) MaxDimension() int { return 4000 }
func (pgvector) MaxTopK() int      { return 100 }

// vectorTable returns the table of an index: vector_ and the first 24 hex
// digits of the SHA-256 of bucket NUL index.
func vectorTable(at core.PhysicalIndex) string {
	sum := sha256.Sum256([]byte(at.Bucket + "\x00" + at.Index))
	return "vector_" + hex.EncodeToString(sum[:])[:24]
}

func qualified(at core.PhysicalIndex) string {
	return pgx.Identifier{"storage_vectors", vectorTable(at)}.Sanitize()
}

// operators returns the operator class and distance operator of a metric.
func operators(m vector.DistanceMetric) (opclass, op string, err error) {
	switch m {
	case vector.Cosine:
		return "halfvec_cosine_ops", "<=>", nil
	case vector.Euclidean:
		return "halfvec_l2_ops", "<->", nil
	}
	return "", "", core.InvalidParameter("distanceMetric", "Unsupported distance metric for pgvector backend: "+string(m))
}

// engineError maps the errors of the engine's statements.
func engineError(err error, resource string, at core.PhysicalIndex) error {
	e := pgError(err)
	if e == nil {
		return err
	}
	switch e.Code {
	case "42P01":
		return core.NotFound(resource, at.Index).Wrap(err)
	case "42P07", codeUniqueViolation:
		return core.Conflict(resource, at.Index).Wrap(err)
	case "21000", "22000", "22P02", "22023":
		return core.InvalidParameter(resource, e.Message).Wrap(err)
	}
	return err
}

// run runs fn in a savepoint, so that a failed statement leaves the
// transaction usable, and maps its errors.
func (p pgvector) run(ctx context.Context, resource string, at core.PhysicalIndex, fn func(v *view) error) error {
	return engineError(p.v.attempt(ctx, fn), resource, at)
}

func (p pgvector) CreateIndex(ctx context.Context, at core.PhysicalIndex, cfg vector.IndexConfig) error {
	if cfg.DataType != vector.DataTypeFloat32 {
		return core.InvalidParameter("dataType", "Unsupported data type for pgvector backend: "+string(cfg.DataType))
	}
	if cfg.Dimension < 1 || cfg.Dimension > p.MaxDimension() {
		return core.InvalidParameter("dimension", fmt.Sprintf("Invalid dimension for pgvector HNSW: %d (must be 1..%d)", cfg.Dimension, p.MaxDimension()))
	}
	opclass, _, err := operators(cfg.DistanceMetric)
	if err != nil {
		return err
	}
	ext, err := p.prefix(ctx)
	if err != nil {
		return err
	}
	return p.run(ctx, "vector-index", at, func(v *view) error {
		table := vectorTable(at)
		_, err := v.exec(ctx, fmt.Sprintf(`CREATE TABLE %s (
				key text COLLATE "C" PRIMARY KEY,
				embedding %shalfvec(%d) NOT NULL,
				metadata jsonb NOT NULL DEFAULT '{}'::jsonb);
			CREATE INDEX %s ON %s USING hnsw (embedding %s%s)`,
			qualified(at), ext, cfg.Dimension, pgx.Identifier{table + "_hnsw"}.Sanitize(), qualified(at), ext, opclass))
		return err
	})
}

func (p pgvector) DeleteIndex(ctx context.Context, at core.PhysicalIndex) error {
	return p.run(ctx, "vector-index", at, func(v *view) error {
		_, err := v.exec(ctx, `DROP TABLE IF EXISTS `+qualified(at))
		return err
	})
}

// embedding formats a vector as a pgvector literal.
func embedding(data []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, f := range data {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// parseEmbedding parses a pgvector literal.
func parseEmbedding(s string) ([]float32, error) {
	s = strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
	if s == "" {
		return []float32{}, nil
	}
	parts := strings.Split(s, ",")
	out := make([]float32, len(parts))
	for i, part := range parts {
		f, err := strconv.ParseFloat(part, 32)
		if err != nil {
			return nil, fmt.Errorf("parse embedding: %w", err)
		}
		out[i] = float32(f)
	}
	return out, nil
}

func (p pgvector) PutVectors(ctx context.Context, at core.PhysicalIndex, vectors []vector.Vector) error {
	type row struct {
		Key       string         `json:"key"`
		Embedding string         `json:"embedding"`
		Metadata  map[string]any `json:"metadata"`
	}
	rows := make([]row, len(vectors))
	for i, vec := range vectors {
		md := vec.Metadata
		if md == nil {
			md = map[string]any{}
		}
		rows[i] = row{Key: vec.Key, Embedding: embedding(vec.Data), Metadata: md}
	}
	// Rows in key order take their locks in a stable order.
	slices.SortFunc(rows, func(a, b row) int { return strings.Compare(a.Key, b.Key) })
	payload, err := json.Marshal(rows)
	if err != nil {
		return fmt.Errorf("encode vectors: %w", err)
	}
	ext, err := p.prefix(ctx)
	if err != nil {
		return err
	}
	return p.run(ctx, "vector", at, func(v *view) error {
		_, err := v.exec(ctx, `INSERT INTO `+qualified(at)+` (key, embedding, metadata)
			SELECT key, embedding::`+ext+`halfvec, metadata
			FROM jsonb_to_recordset($1::jsonb) AS x(key text, embedding text, metadata jsonb)
			ON CONFLICT (key) DO UPDATE SET embedding = EXCLUDED.embedding, metadata = EXCLUDED.metadata`,
			string(payload))
		return err
	})
}

// decodeVectorMetadata decodes stored metadata, keeping numbers as written.
func decodeVectorMetadata(raw []byte) (map[string]any, error) {
	md := map[string]any{}
	if len(raw) == 0 {
		return md, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&md); err != nil {
		return nil, fmt.Errorf("decode metadata: %w", err)
	}
	return md, nil
}

// columns returns the select list of a read.
func columns(data, metadata bool) string {
	cols := "key"
	if data {
		cols += ", embedding::text AS embedding"
	} else {
		cols += ", NULL::text AS embedding"
	}
	if metadata {
		cols += ", metadata"
	} else {
		cols += ", NULL::jsonb AS metadata"
	}
	return cols
}

type vectorRow struct {
	Key       string  `db:"key"`
	Embedding *string `db:"embedding"`
	Metadata  []byte  `db:"metadata"`
}

func (r vectorRow) vector(data, metadata bool) (vector.Vector, error) {
	out := vector.Vector{Key: r.Key}
	var err error
	if data && r.Embedding != nil {
		if out.Data, err = parseEmbedding(*r.Embedding); err != nil {
			return out, err
		}
	}
	if metadata {
		if out.Metadata, err = decodeVectorMetadata(r.Metadata); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (p pgvector) read(ctx context.Context, at core.PhysicalIndex, data, metadata bool, sql string, args ...any) ([]vector.Vector, error) {
	var rows []vectorRow
	err := p.run(ctx, "vector", at, func(v *view) error {
		var err error
		rows, err = collect[vectorRow](ctx, v, `SELECT `+columns(data, metadata)+` FROM `+qualified(at)+` `+sql, args...)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]vector.Vector, len(rows))
	for i, r := range rows {
		if out[i], err = r.vector(data, metadata); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (p pgvector) GetVectors(ctx context.Context, at core.PhysicalIndex, keys []string, data, metadata bool) ([]vector.Vector, error) {
	return p.read(ctx, at, data, metadata, `WHERE key = ANY($1::text[]) ORDER BY key`, keys)
}

func (p pgvector) ListVectors(ctx context.Context, at core.PhysicalIndex, q core.VectorListQuery) (core.VectorPage, error) {
	var (
		where []string
		args  vector.Args
	)
	if q.After != "" {
		where = append(where, "key > "+args.Add(q.After))
	}
	if q.SegmentCount != nil {
		where = append(where, fmt.Sprintf("mod(abs(hashtext(key)::bigint), %s::bigint) = %s::bigint",
			args.Add(*q.SegmentCount), args.Add(*q.SegmentIndex)))
	}
	sql := ""
	if len(where) > 0 {
		sql = "WHERE " + strings.Join(where, " AND ")
	}
	sql += " ORDER BY key LIMIT " + args.Add(q.Limit+1)
	out, err := p.read(ctx, at, q.ReturnData, q.ReturnMetadata, sql, args...)
	if err != nil {
		return core.VectorPage{}, err
	}
	page := core.VectorPage{Vectors: out}
	if len(out) > q.Limit {
		page.Vectors = out[:q.Limit]
		page.NextToken = page.Vectors[q.Limit-1].Key
	}
	return page, nil
}

func (p pgvector) QueryVectors(ctx context.Context, at core.PhysicalIndex, q core.VectorQuery) (core.VectorQueryResult, error) {
	_, op, err := operators(q.Metric)
	if err != nil {
		return core.VectorQueryResult{}, err
	}
	ext, err := p.prefix(ctx)
	if err != nil {
		return core.VectorQueryResult{}, err
	}
	op = operator(ext, op)
	var args vector.Args
	target := args.Add(embedding(q.Vector)) + "::" + ext + "halfvec"
	where := ""
	if q.Filter != nil {
		where = "WHERE " + q.Filter.SQL("metadata", &args)
	}
	sql := fmt.Sprintf(`SELECT key, embedding %[1]s %[2]s AS distance, %[3]s FROM %[4]s %[5]s
		ORDER BY embedding %[1]s %[2]s LIMIT %[6]s`,
		op, target, metadataColumn(q.ReturnMetadata), qualified(at), where, args.Add(q.TopK))
	type match struct {
		Key      string  `db:"key"`
		Distance float64 `db:"distance"`
		Metadata []byte  `db:"metadata"`
	}
	var rows []match
	err = p.run(ctx, "vector-index", at, func(v *view) error {
		if _, err := v.exec(ctx, `SELECT set_config('hnsw.ef_search', $1, true)`, strconv.Itoa(max(q.TopK, minEfSearch))); err != nil {
			return err
		}
		var err error
		rows, err = collect[match](ctx, v, sql, args...)
		return err
	})
	if err != nil {
		return core.VectorQueryResult{}, err
	}
	out := core.VectorQueryResult{DistanceMetric: q.Metric, Vectors: make([]core.VectorMatch, len(rows))}
	for i, r := range rows {
		m := core.VectorMatch{Key: r.Key}
		if q.ReturnDistance {
			m.Distance = json.Number(strconv.FormatFloat(r.Distance, 'g', -1, 64))
		}
		if q.ReturnMetadata {
			if m.Metadata, err = decodeVectorMetadata(r.Metadata); err != nil {
				return core.VectorQueryResult{}, err
			}
		}
		out.Vectors[i] = m
	}
	return out, nil
}

func metadataColumn(metadata bool) string {
	if metadata {
		return "metadata"
	}
	return "NULL::jsonb AS metadata"
}

func (p pgvector) DeleteVectors(ctx context.Context, at core.PhysicalIndex, keys []string) error {
	return p.run(ctx, "vector", at, func(v *view) error {
		_, err := v.exec(ctx, `DELETE FROM `+qualified(at)+` WHERE key = ANY($1::text[])`, keys)
		return err
	})
}
