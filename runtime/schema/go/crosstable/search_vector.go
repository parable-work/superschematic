package crosstable

import (
	"context"
	"fmt"
	"strings"
)

// rankByVector is a search by vector alone (#740), the TypeScript
// runtime's vector-only branch of rankIndex: every index row conditions keep
// whose embedding is of model and of vector's length, by cosine similarity,
// best first, then database (when set), table and key; one page of them and
// how many there are, each matched by its title.
func rankByVector(ctx context.Context, h Host, at rankedIndex, input rankInput, what string) (rankOutput, error) {
	if input.embeddings == nil {
		return rankOutput{}, invalid("%s: a vector needs embeddings, which say its model", what)
	}
	vector, err := unit(input.vector)
	if err != nil {
		return rankOutput{}, err
	}
	args := append([]any(nil), input.args...)
	conditions := append([]string(nil), input.conditions...)
	param := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	v := param(vector)
	conditions = append(conditions, "si.embedding IS NOT NULL", "si.embedding_model = "+param(input.embeddings.Model)+"::text", "cardinality(si.embedding) = cardinality("+v+"::float8[])")
	names, ties, picked := "si.source_table, si.source_key", "h.source_table, h.source_key", "p.source_table, p.source_key"
	if at.databases {
		names = "si.database, " + names
		ties = "h.database, " + ties
		picked = "p.database, " + picked
	}
	sql := `WITH hits AS (
      SELECT ` + names + `, si.title,
        (SELECT sum(a * b) FROM unnest(si.embedding, ` + v + `::float8[]) AS t(a, b)) AS similarity
      FROM ` + at.index + ` AS si
      WHERE ` + strings.Join(conditions, " AND ") + `
    ),
    ranked AS (
      SELECT h.*, row_number() OVER (ORDER BY h.similarity DESC, ` + ties + `) AS place FROM hits AS h
    )
    SELECT c.total, ` + picked + `, p.title, p.place
    FROM (SELECT count(*) AS total FROM hits) AS c
    LEFT JOIN (SELECT * FROM ranked ORDER BY place LIMIT ` + fmt.Sprint(input.limit) + ` OFFSET ` + fmt.Sprint(input.offset) + `) AS p ON TRUE
    ORDER BY p.place`
	rows, err := h.Query(h.System(ctx), sql, args...)
	if err != nil {
		return rankOutput{}, err
	}
	out := rankOutput{reranked: true}
	if len(rows) > 0 {
		out.total = int(integer(rows[0], "total"))
	}
	for _, row := range rows {
		if row["source_table"] == nil {
			continue
		}
		title := text(row, "title")
		snippet := []SnippetPart{}
		if title != "" {
			snippet = append(snippet, SnippetPart{Text: title})
		}
		item := rankedRow{
			table:   text(row, "source_table"),
			key:     text(row, "source_key"),
			title:   title,
			matched: "title",
			snippet: snippet,
			place:   input.offset + len(out.rows) + 1,
		}
		if at.databases {
			item.database = text(row, "database")
		}
		out.rows = append(out.rows, item)
	}
	return out, nil
}
