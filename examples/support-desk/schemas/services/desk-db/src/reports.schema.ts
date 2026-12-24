import { Generic, Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import { query } from "@superschematic/db";

export abstract class CustomerLoadParams {
  since: Temporal.DateTime;
  limit: Validate<Generic.Int64, { min: 1; max: 100 }>;
}

export abstract class CustomerLoadRow {
  customerId: Identity.UUID;
  customerName: string;
  tickets: Generic.Int64;
  unsolved: Generic.Int64;
  comments: Generic.Int64;
  oldestUnsolvedAt: Nullable<Temporal.DateTime>;
}

// How much work each customer is: the tickets they opened since a day, how
// many are not solved, and how long the oldest of those has waited.
//
// A declared query is the one place for SQL of our own. The build types it
// as orm.queries.customerLoad(params), and `superschematic queries verify`
// prepares it on Postgres and records what it verified in queries.lock,
// which `check` holds it to. :audience(t) keeps it to the tickets its caller
// may read, as every repository read is kept.
@query<CustomerLoadParams, CustomerLoadRow>({
  sql: `SELECT c.id AS customer_id,
           c."name" AS customer_name,
           COUNT(DISTINCT t.id) AS tickets,
           COUNT(DISTINCT t.id) FILTER (WHERE t.status IN ('open', 'pending')) AS unsolved,
           COUNT(tc.id) AS comments,
           MIN(t.created_at) FILTER (WHERE t.status IN ('open', 'pending')) AS oldest_unsolved_at
    FROM customer c
    JOIN ticket t ON t.customer_id = c.id AND :audience(t)
    LEFT JOIN ticket_comment tc ON tc.ticket_id = t.id AND :audience(tc)
    WHERE t.created_at >= :since
    GROUP BY c.id, c."name"
    ORDER BY unsolved DESC, tickets DESC, c."name"
    LIMIT :limit`,
  notNull: ["tickets", "unsolved", "comments"]
})
export abstract class CustomerLoad {}
