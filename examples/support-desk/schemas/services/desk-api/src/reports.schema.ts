import { Generic, Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import { Authenticated, HttpMethod, QueryParam, docs, mcp, requirePermission, rest } from "@superschematic/api";

export abstract class CustomerLoadView {
  customerId: Identity.UUID;
  customerName: string;
  tickets: Generic.Int64;
  unsolved: Generic.Int64;
  comments: Generic.Int64;
  oldestUnsolvedAt: Nullable<Temporal.DateTime>;
}

export class Reports extends Authenticated {
  // desk-db's declared query customerLoad: a report over three tables, which
  // no table operation reads.
  @rest(HttpMethod.GET, "reports/customer-load")
  @requirePermission(["reports.read"])
  @docs({
    title: "Customer load",
    description:
      "The customers with the most work: each one's tickets opened in the last `days` days, how many are not solved, their comments, and when the oldest unsolved ticket was opened.",
    capability: "reports.customer-load",
    lifecycle: "active",
    visibility: "public",
    replayMode: "read_only"
  })
  @mcp({ handle: "customer_load" })
  customerLoad(days: QueryParam<Validate<Generic.Int64, { min: 1; max: 365 }>>): CustomerLoadView[] {
    throw new Error("schema declaration only");
  }
}
