import { audience, classification, classificationPolicy, key } from "./index";
import type { AutoGenerate, IfcMode } from "./index";

@classificationPolicy({
  name: "personnel",
  levels: ["none", "internal", "confidential"],
})
export abstract class PersonnelPolicy {}

@audience<CandidateNote>({ owner: "ownerId" })
@classification<CandidateNote>({
  policy: PersonnelPolicy,
  field: "sensitivity",
  monotonic: true,
  overridePermission: "personnel.declassify",
})
export abstract class CandidateNote {
  @key id!: AutoGenerate<string>;
  ownerId!: string;
  sensitivity!: "none" | "internal" | "confidential";
  body!: string;
}

@classification<SecretRoster>({
  policy: "personnel",
  level: "confidential",
})
export abstract class SecretRoster {
  @key id!: AutoGenerate<string>;
  title!: string;
}

const _mode: IfcMode = "ask-declassify";
void _mode;
