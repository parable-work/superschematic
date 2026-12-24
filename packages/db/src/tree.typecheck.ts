// Type-level checks of Tree<T, C> (#1360). Nothing imports this file:
// `bun run typecheck`, which `make ts` runs, checks it, and fails on an
// expected error (@ts-expect-error) that no longer errors.
import type { Nullable } from "@superschematic/schema";
import type { Ordered, Relation, Tree, TreeOn } from "./index";

// A workspace's pages: one under another by parent, in a person's order,
// each answered with its title, thirty days in the trash.
export abstract class Page implements
  Tree<Page, {
    parent: "parent";
    order: "rank";
    label: "title";
    maxDepth: 32;
    maxRows: 500;
    trash: { purgeAfterDays: 30 };
  }>
{
  id: string;
  title: string;
  parent: Nullable<Relation<Page>>;
  rank: Ordered<{ within: "parent" }>;
}

// The fewest members: the parent.
const fewest: TreeOn<Page> = { parent: "parent" };

// @ts-expect-error Tree names the relation that holds the parent
type NoParent = Tree<Page, { order: "rank" }>;
// @ts-expect-error parent names a relation of the table
type NoRelation = Tree<Page, { parent: "title" }>;
// @ts-expect-error label names a field of the table
type NoSuchField = Tree<Page, { parent: "parent"; label: "name" }>;
// @ts-expect-error a trash says when it purges
type NoDays = Tree<Page, { parent: "parent"; trash: {} }>;
// @ts-expect-error a config names no other member
const unknownMember: TreeOn<Page> = { parent: "parent", by: "title" };
