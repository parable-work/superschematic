// This test alone reaches across the two packages. Their published .d.ts
// files only refer to local modules. The rules fixture checks every serde
// field and variant. Check the HTTP names in both directions as well.
import type * as Host from './rules.js';
import type * as Rules from '../../../rules/typescript/src/contract.js';

export { CONTRACT, type Full } from '../../../rules/typescript/test/contract-vectors.testing.js';

type Same<A, B> = [A, B] extends [B, A] ? true : false;
type Holds<T extends readonly true[]> = T;
export type Covered = Holds<[
  Same<Host.CoreAction, Rules.Action>,
  Same<Host.CoreAnchor, Rules.Anchor>,
  Same<Host.CoreAnswer, Rules.Answer>,
  Same<Host.CoreAnswered, Rules.Answered>,
  Same<Host.CoreAnswers, Rules.Answers>,
  Same<Host.CoreCaller, Rules.Caller>,
  Same<Host.CoreChangeSet, Rules.ChangeSet>,
  Same<Host.CoreCode, Rules.Code>,
  Same<Host.CoreCommand, Rules.Command>,
  Same<Host.CoreCursor, Rules.Cursor>,
  Same<Host.CoreDeadlineChange, Rules.DeadlineChange>,
  Same<Host.CoreDeadlineRef, Rules.DeadlineRef>,
  Same<Host.CoreDecisionReceipt, Rules.DecisionReceipt>,
  Same<Host.CoreFieldSpec, Rules.FieldSpec>,
  Same<Host.CoreKeyedRow, Rules.KeyedRow>,
  Same<Host.CoreLinkedRows, Rules.LinkedRows>,
  Same<Host.CoreOutboxEvent, Rules.OutboxEvent>,
  Same<Host.CoreOutcome, Rules.Outcome>,
  Same<Host.CoreReadRequest, Rules.ReadRequest>,
  Same<Host.CoreRefusal, Rules.Refusal>,
  Same<Host.CoreRelationSpec, Rules.RelationSpec>,
  Same<Host.CoreRow, Rules.Row>,
  Same<Host.CoreRowChange, Rules.RowChange>,
  Same<Host.CoreRowImage, Rules.RowImage>,
  Same<Host.CoreRowRef, Rules.RowRef>,
  Same<Host.CoreRowWrite, Rules.RowWrite>,
  Same<Host.CoreSharedRow, Rules.SharedRow>,
  Same<Host.CoreSharedRowWrite, Rules.SharedRowWrite>,
  Same<Host.CoreSignal, Rules.Signal>,
  Same<Host.CoreStep, Rules.Step>,
  Same<Host.CoreSubRow, Rules.SubRow>,
  Same<Host.CoreSubRowWrite, Rules.SubRowWrite>,
  Same<Host.CoreTableRef, Rules.TableRef>,
  Same<Host.CoreTypeSpec, Rules.TypeSpec>,
  Same<Host.CoreUseSpec, Rules.UseSpec>,
  Same<Host.CoreWriteKind, Rules.WriteKind>,
  Same<Host.RuleListOp, Rules.ListOp>,
]>;
