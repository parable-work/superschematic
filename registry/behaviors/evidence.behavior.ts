// Evidence's class. The build derives evidence.behavior.json from it.
import { Generic, Temporal } from "superscalar";
import { declaresBehavior, subTable, type Integer, type JsonSchema } from "@superschematic/db";

type SchemaName = JsonSchema<string, { pattern: "^[A-Za-z][A-Za-z0-9_-]{0,127}$" }>;
type Named = JsonSchema<string, { minLength: 1 }>;

interface EvidenceConfig {
  /** Allowed source types, each composing Evidence with an empty config. */
  schemas?: JsonSchema<SchemaName[], { minItems: 1; uniqueItems: true }>;
  /** Workflow states that require at least one citation and all reviews current. */
  gatedStates?: JsonSchema<Named[], { minItems: 1; uniqueItems: true }>;
  /** Permission to record or renew a review and inspect stale citations. */
  reviewPermission?: Named;
  /** The use id of the Workflow to gate when the type has several. */
  status?: Named;
}

interface ReviewParams {
  /** One of the configured source types. */
  schema: SchemaName;
  /** The reviewed source row's key. */
  id: JsonSchema<string, { minLength: 1; maxLength: 256 }>;
  /** The evidenceOrigin on the source row that was reviewed. */
  origin: Named;
  /** The source row version that was reviewed. */
  version: JsonSchema<Integer, { minimum: 1 }>;
}

interface ReviewResult {
  /** The number of this review on the row. */
  review: Integer;
}

interface ListStaleResult {
  /** True if no source was cited, or any review is stale or cannot be checked. */
  needsReview: boolean;
  /** Current versions of changed sources the caller can still read. */
  items: {
    schema: string;
    id: string;
    origin: string;
    version: Integer;
  }[];
}

enum EvidenceVeto {
  /** A review is absent, out of date, or cannot be checked by this caller. */
  review_required,
}

/**
 * Pins reviewed versions of source rows and checks them again at a Workflow
 * transition. A source type uses an empty config. A reviewing type supplies
 * schemas, gatedStates and reviewPermission together.
 */
@declaresBehavior({ vetoes: EvidenceVeto })
export abstract class Evidence<C extends EvidenceConfig> {
  /** Identifies one creation of a row even when a deleted key is reused. */
  origin: string;

  /**
   * Records a first review of a readable source at the supplied version.
   * @writes
   * @checks reviewPermission
   */
  abstract cite(params: ReviewParams): ReviewResult;

  /**
   * Appends a new review of a cited source, preserving previous reviews.
   * @writes
   * @checks reviewPermission
   */
  abstract revalidate(params: ReviewParams): ReviewResult;

  /**
   * Checks each citation against the caller's view of the source.
   * @checks reviewPermission
   */
  abstract listStale(): ListStaleResult;

  /** Review history ordered by review number. The latest review of each source governs. */
  @subTable({ key: "number" })
  static reviews = class {
    /** Increasing review number, padded so keys sort in review order. */
    number: string;
    /** The source type. */
    sourceType: string;
    /** The source row's key. */
    sourceKey: string;
    /** The identity of the source row at review time. */
    sourceOrigin: string;
    /** The reviewed source version. */
    sourceVersion: Generic.Int64;
    /** The reviewing caller's subject. */
    reviewedBy: string;
    /** When the caller reviewed this version. */
    reviewedAt: Temporal.DateTime;
  };
}
