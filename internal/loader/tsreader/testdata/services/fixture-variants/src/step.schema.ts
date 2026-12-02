import { Variant, behavior } from "@superschematic/schema";

export enum StepKind {
  Verify = "verify",
  Review = "review",
  Note = "note"
}

export abstract class Check {
  name: string;
  ok: boolean;
}

export abstract class VerifyResult {
  passed: boolean;
  checks?: Check[];
}

export abstract class ReviewResult {
  approved: boolean;
  notes?: string;
}

export type StepResult = Variant<"kind", { verify: VerifyResult; review: ReviewResult }>;

@behavior("Constants", { fields: ["kind"] })
export abstract class Step {
  title: string;
  kind: StepKind;
  result?: StepResult;
}
