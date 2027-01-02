package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
)

// neighbour is a row a nearest scan keeps on SQLite: its cells, its
// distance from the vector, and its place in the scan.
type neighbour struct {
	cells    []any
	distance float64
	at       int
}

// Nearest runs query, a table's nearest scan on SQLite (#662): each row's
// columns in order, then its vector's JSON text. SQLite has no distance of
// two vectors and no index that serves one, so the repository computes each
// row's distance by the metric (vectorDistance) and answers the k nearest,
// nearest first, each as its members with its distance: two rows of one
// distance in the order the scan read them, and a NaN distance, which the
// cosine distance from a vector of zeros is, last, as Postgres orders NaN.
// It holds no more than 2k rows' cells at once.
func (t *Table) Nearest(ctx context.Context, q Querier, query string, args []any, metric string, vector []float32, k int) ([]*Row, []float64, error) {
	query, args = RewriteSearch(ctx, q, query, args)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, Failure(err)
	}
	defer func() { _ = rows.Close() }()
	target := make([]float64, len(vector))
	for i, x := range vector {
		target[i] = float64(x)
	}
	order := func(a, b neighbour) int {
		aNaN, bNaN := math.IsNaN(a.distance), math.IsNaN(b.distance)
		switch {
		case aNaN != bNaN:
			if aNaN {
				return 1
			}
			return -1
		case !aNaN && a.distance < b.distance:
			return -1
		case !aNaN && a.distance > b.distance:
			return 1
		}
		return a.at - b.at
	}
	var kept []neighbour
	for at := 0; rows.Next(); at++ {
		cells := make([]any, len(t.Columns)+1)
		targets := make([]any, len(cells))
		for i := range cells {
			targets[i] = &cells[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, nil, Failure(err)
		}
		var text string
		switch v := cells[len(t.Columns)].(type) {
		case nil:
			continue
		case string:
			text = v
		case []byte:
			text = string(v)
		default:
			return nil, nil, fmt.Errorf("orm: %s holds a vector as %T, not its JSON text", t.TypeName, v)
		}
		var numbers []float64
		if err := json.Unmarshal([]byte(text), &numbers); err != nil {
			return nil, nil, fmt.Errorf("orm: %s holds %q, which is no vector: %w", t.TypeName, text, err)
		}
		distance, err := t.vectorDistance(metric, numbers, target)
		if err != nil {
			return nil, nil, fmt.Errorf("orm: %s: %w", t.TypeName, err)
		}
		kept = append(kept, neighbour{cells: cells[:len(t.Columns)], distance: distance, at: at})
		if len(kept) >= 2*k {
			slices.SortFunc(kept, order)
			kept = kept[:k]
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, Failure(err)
	}
	slices.SortFunc(kept, order)
	if len(kept) > k {
		kept = kept[:k]
	}
	records := make([]*Row, len(kept))
	distances := make([]float64, len(kept))
	for i, n := range kept {
		record, err := t.recordOf(n.cells)
		if err != nil {
			return nil, nil, err
		}
		records[i], distances[i] = record, n.distance
	}
	return records, distances, nil
}

// vectorDistance is the distance of the vector a from b by the metric, as
// pgvector computes it (sqlutil.VectorDistance), which nearest orders rows
// by on SQLite (#662): the cosine distance is 1 less the cosine similarity,
// held to [-1, 1], and NaN when either vector is all zeros; the L2 distance
// the Euclidean distance; the inner product's distance the negative inner
// product.
func (t *Table) vectorDistance(metric string, a, b []float64) (float64, error) {
	if len(a) != len(b) {
		return 0, fmt.Errorf("a vector of %d dimensions has no distance from one of %d", len(a), len(b))
	}
	var dot, normA, normB, squares float64
	for i := range a {
		dot += a[i] * b[i]
		normA += a[i] * a[i]
		normB += b[i] * b[i]
		d := a[i] - b[i]
		squares += d * d
	}
	switch metric {
	case t.Engine.VectorCosine:
		similarity := dot / math.Sqrt(normA*normB)
		if math.IsNaN(similarity) {
			return math.NaN(), nil
		}
		return 1 - math.Max(-1, math.Min(1, similarity)), nil
	case t.Engine.VectorL2:
		return math.Sqrt(squares), nil
	case t.Engine.VectorInnerProduct:
		return -dot, nil
	}
	return 0, fmt.Errorf("Nearest orders by %s, %s or %s, not %q", t.Engine.VectorCosine, t.Engine.VectorL2, t.Engine.VectorInnerProduct, metric)
}
