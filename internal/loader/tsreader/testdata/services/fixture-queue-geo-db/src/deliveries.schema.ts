import { Geo, Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { queue } from "@superschematic/db";

// Planned when a courier takes an order: where to leave it, how long the
// courier waits there, and the stops and splits along the route. Postgres
// holds a location as a POINT (or POINT[]) and a duration as an INTERVAL
// (or INTERVAL[]).
@queue({ retries: 2, backoff: "30s" })
export abstract class DeliveryPlanned {
  orderId: Identity.UUID;

  dropAt: Geo.Location;

  wait: Temporal.Duration;

  meetAt: Nullable<Geo.Location>;

  grace: Nullable<Temporal.Duration>;

  stops: Geo.Location[];

  splits: Temporal.Duration[];

  detours: Nullable<Geo.Location[]>;

  pauses: Nullable<Temporal.Duration[]>;
}

// Planned durations for a run without locations: Postgres holds them as
// INTERVAL[] and SQLite as JSON arrays of canonical duration text.
@queue({ retries: 2, backoff: "30s" })
export abstract class IntervalsPlanned {
  orderId: Identity.UUID;

  splits: Temporal.Duration[];

  pauses: Nullable<Temporal.Duration[]>;
}
