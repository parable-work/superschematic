// Shared by the General schema and table behavior config checks.
export type Equal<A, B> = (<T>() => T extends A ? 1 : 2) extends <T>() => T extends B ? 1 : 2 ? true : false;

type Primitive = string | number | boolean | bigint | symbol | null | undefined;
type Keys<T> = T extends unknown ? keyof T : never;
type Member<T, K> = T extends unknown ? (K extends keyof T ? NonNullable<T[K]> : never) : never;
export type ElementOf<T> = T extends readonly (infer E)[] ? E : never;
type Dot<P extends string> = P extends "" ? "" : `${P}.`;

/**
 * The members of S that H leaves out, at any depth, each by its path:
 * transitions[].by, rollups.${string}.exemptions. A member either side
 * types unknown is not looked into.
 */
type Omitted<H, S, P extends string = ""> = unknown extends H
  ? never
  : unknown extends S
    ? never
    :
        | ArrayOmitted<Extract<H, readonly unknown[]>, Extract<S, readonly unknown[]>, P>
        | ObjectOmitted<Exclude<H, Primitive | readonly unknown[]>, Exclude<S, Primitive | readonly unknown[]>, P>;
type ArrayOmitted<H, S, P extends string> = [H] extends [never]
  ? never
  : [S] extends [never]
    ? never
    : Omitted<ElementOf<H>, ElementOf<S>, `${P}[]`>;
type ObjectOmitted<H, S, P extends string> = [H] extends [never]
  ? never
  : [S] extends [never]
    ? never
    : {
        // A table narrows a schema's string index to its own field names.
        // Check the values at those keys, including their nested members.
        [K in Keys<S> & string]: [K & Keys<H>] extends [never]
          ? `${Dot<P>}${K}`
          : Omitted<Member<H, K & Keys<H>>, Member<S, K>, `${Dot<P>}${K}`>;
      }[Keys<S> & string];

/** H accepts only configs S accepts. */
type Sound<H, S> = [H] extends [S] ? true : "the type accepts a config its schema refuses";
/** H names no member S lacks. */
type Known<H, S> = [Omitted<S, H>] extends [never] ? true : { notInSchema: Omitted<S, H> };
/** The members of S that H leaves out are Left. */
type LeavesOut<H, S, Left> = Equal<Omitted<H, S>, Left> extends true ? true : { leftOut: Omitted<H, S> };
/** H matches S, leaving out Left. */
export type Matches<H, S, Left = never> =
  Sound<H, S> extends true ? (Known<H, S> extends true ? LeavesOut<H, S, Left> : Known<H, S>) : Sound<H, S>;
