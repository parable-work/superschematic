// Reactions's class (D103): the build derives reactions.behavior.json from it
// (make behaviors), which the behaviors' core and the engine read.
import { declaresBehavior, type Hears, type JsonSchema, type Names } from "@superschematic/db";

/** A string that is not empty. */
type Named = JsonSchema<string, { minLength: 1 }>;

/**
 * What a then sets a field to: a string, a number or a boolean, null, which
 * clears it, { field }, the value an own field of the instance the rule
 * heard holds when the rule runs, { next }, the instance that follows the
 * one a to-one relation points to, { literal }, any value, or { key: true },
 * the key of the instance the rule heard.
 */
type SetValue = JsonSchema<unknown, { type: ["string", "number", "boolean", "null"] }> | {
  /**
   * An own field of the instance whose write the rule heard, by JSON key, a
   * to-one relation by its name, which gives the key it holds: the instance
   * itself for an enters or a changes rule, the linking instance for an
   * allTerminal or an anyTerminal rule.
   */
  field: Named;
} | {
  /**
   * For a to-one relation: the instance of its schema that follows the one it
   * points to now, by by and then by key, among those whose within holds what
   * that one's holds; null when none follows.
   */
  next: {
    /** The field of the relation's schema the instances are ordered by. */
    by: Named;
    /** The field of the relation's schema the instances share. */
    within: Named;
  };
} | {
  /**
   * The value as it is: what a date-time, a UUID or a JSON field takes, as
   * well as a string, a number, a boolean or null. A date-time is its ISO
   * 8601 text with an offset, a UUID its hyphenated text.
   */
  literal: unknown;
} | {
  /**
   * The key of the instance whose write the rule heard, which a to-one
   * relation to its schema, or a field of its key's type, takes: the
   * instance itself for an enters or a changes rule, the linking instance
   * for an allTerminal or an anyTerminal rule.
   */
  key: true;
};

interface ReactionsConfig {
  /** The rules, each one when and one then, in the order they run. */
  rules: JsonSchema<{
    /**
     * What sets the rule off: one of enters, changes, allTerminal,
     * anyTerminal, holds and revised.
     */
    when: JsonSchema<{
      /**
       * A state of the type's Workflow: the rule fires when the instance's
       * status becomes it, by a create or a transition.
       */
      enters?: Named;
      /**
       * The rule fires when a create, an update or an operation of the
       * instance moves the value of field: to to when it is given, from from
       * when it is given. A create moves a field from absent; a delete sets
       * nothing off.
       */
      changes?: {
        /**
         * An own field of the type, by its JSON key, or a field of a behavior
         * the type lists, by qualified name (Workflow.status), a member path
         * after it allowed (Lease.ended.reason). A volatile field, which
         * moves at a read with no event, and Workflow.enteredAt, which moves
         * with the status, are refused.
         */
        field: JsonSchema<string, { pattern: "^[^.]+(\\.[^.]+)*$"; maxLength: 512 }>;
        /** The value the field moves to; any value when absent. */
        to?: unknown;
        /**
         * The value the field moves from; any value when absent. A create
         * moves a field from absent, which from never names.
         */
        from?: unknown;
      };
      /**
       * The rule fires on an instance when an instance of schema that links
       * to it through link changes or goes, and every instance that links to
       * it there is in a terminal state of its own schema's Workflow, with an
       * outcome outcomes lists when it is given, at least one.
       */
      allTerminal?: Hears<{
        /**
         * The schema of the linking instances, which composes Links and
         * Workflow.
         */
        schema: JsonSchema<string, { pattern: "^[A-Za-z][A-Za-z0-9_-]{0,127}$" }>;
        /**
         * The link of that schema's Links config that points at this type's
         * schema.
         */
        link: JsonSchema<string, { pattern: "^[a-z][A-Za-z0-9]{0,63}$" }>;
        /**
         * The outcomes a linking instance's terminal state must have; every
         * outcome when absent.
         */
        outcomes?: JsonSchema<("success" | "failure" | "neutral")[], { minItems: 1; uniqueItems: true }>;
      }>;
      /**
       * The rule fires on an instance when an instance of schema that links
       * to it through link enters a terminal state of its own schema's
       * Workflow whose outcome outcomes lists, by a create or a transition,
       * or is linked to it while in one.
       */
      anyTerminal?: Hears<{
        /**
         * The schema of the linking instances, which composes Links and
         * Workflow.
         */
        schema: JsonSchema<string, { pattern: "^[A-Za-z][A-Za-z0-9_-]{0,127}$" }>;
        /**
         * The link of that schema's Links config that points at this type's
         * schema.
         */
        link: JsonSchema<string, { pattern: "^[a-z][A-Za-z0-9]{0,63}$" }>;
        /** The outcomes of the terminal states that set the rule off. */
        outcomes: JsonSchema<("success" | "failure" | "neutral")[], { minItems: 1; uniqueItems: true }>;
      }>;
      /**
       * An all or any rollup of the type's Rollups config: the rule fires on
       * an instance when an instance of the rollup's schema changes, links,
       * unlinks or goes, and that change makes the rollup hold: it holds
       * after it, and would not with that instance as it was before it, the
       * other linked instances as they are when the rule runs.
       */
      holds?: JsonSchema<string, { pattern: "^[a-z][A-Za-z0-9]{0,63}$" }>;
      /**
       * The rule fires on an instance when the instance its link points to
       * gains a new revision of Revisions, or, when its schema composes
       * Branches, a new release (releaseCommit). For a link pinned to a
       * revision, only an instance a new revision leaves stale, and for one
       * pinned to a release, only an instance a new release leaves stale.
       */
      revised?: {
        /** A link of the type's Links config. */
        link: JsonSchema<string, { pattern: "^[a-z][A-Za-z0-9]{0,63}$" }>;
      };
    }, { minProperties: 1; maxProperties: 1 }>;
    /**
     * What the rule does, one of the two: move the instance, or the instance
     * its link points to, to a state through Workflow's transition, or set
     * own fields of it, as an update of its own.
     */
    then: JsonSchema<{
      /** The state to move the target to. */
      transition?: Named;
      /**
       * Own fields of the target to set, by JSON key, a to-one relation by
       * its name. The write is an update of the target: its validation,
       * every behavior's guard, Revisions and its change queue meet it as
       * they meet any update, and a target whose guards refuse it is left as
       * it is. A key, an audit field and a field a behavior owns are refused.
       */
      set?: JsonSchema<Record<string, SetValue>, { minProperties: 1; maxProperties: 64 }>;
      /**
       * A link of the type's Links config: the target is the instance it
       * points to. The instance itself when absent.
       */
      link?: JsonSchema<string, { pattern: "^[a-z][A-Za-z0-9]{0,63}$" }>;
      /**
       * With a set and no link: the targets are the instances of schema that
       * link to this one through link, those whose status has no outcome when
       * unfinished is true, each set in an update of its own. A command sets
       * 200 at most and goes on with the rest in another, from a deadline on
       * the instance that is due at once.
       */
      each?: {
        /** The schema of the instances to set, which links to this one. */
        schema: JsonSchema<string, { pattern: "^[A-Za-z][A-Za-z0-9_-]{0,127}$" }>;
        /** The link of that schema that points to this type's schema. */
        link: JsonSchema<string, { pattern: "^[a-z][A-Za-z0-9]{0,63}$" }>;
        /**
         * Only the instances whose status has no outcome: not in a terminal
         * state of their schema's Workflow, nor one its finished names.
         */
        unfinished?: boolean;
      };
    }, { oneOf: [{ required: ["transition"] }, { required: ["set"] }] }>;
  }[], { minItems: 1; maxItems: 64 }>;
  /**
   * The field of the type whose Workflow the rules read and move: an enters
   * rule's, a changes rule's on the status, and a then without a link.
   * Implied when the type has one Workflow; needed when it has several. A
   * type anchored Workflow is named Workflow.
   */
  status?: Names<Named, "workflow">;
}

/**
 * Rules that move Workflow statuses and set fields after a change commits:
 * when the instance's status enters a state, when a field of the instance,
 * its own or a behavior's, changes, when every instance that links to it
 * through a link is in a terminal state, optionally one with a listed
 * outcome, when one of them enters a terminal state with a listed outcome,
 * when an all or any rollup of the instance comes to hold, or when the
 * instance one of its links points to gains a revision or a release, move the
 * instance, or the instance one of its links points to, to a state, or set
 * own fields of it, or of each instance of another schema that links to it.
 * An engine runs them after the commit, as the principal it names for its
 * runner, so a rule never refuses the change that set it off. A target
 * already in the state, with no transition to it, or whose guards refuse is
 * left as it is.
 */
@declaresBehavior({ requires: ["Workflow"], hearsChanges: true, armsDeadlines: true })
export abstract class Reactions<C extends ReactionsConfig> {
}
