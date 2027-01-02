import { Generic, Identity, Temporal } from "superscalar";
import { Default, Nullable, RichText, Validate, check } from "@superschematic/schema";
import { Authenticated, HttpMethod, decrypted, paginated, rest, source, tableOperation } from "@superschematic/api";
import { Card, CardStage, Memo, Sticker, Tag } from "@schemas/fixture-nulls-db";

// A card as its readers see it.
@source(Card)
export abstract class CardView {
  id: Identity.UUID;
  title: string;
  priority: Generic.Int64;
  parentId: Nullable<Identity.UUID>;
  note: Nullable<string>;
  @decrypted
  passcode: Nullable<string>;
  body: Nullable<RichText>;
  stage: Nullable<CardStage>;
  estimate: Nullable<number>;
  points: Nullable<Generic.Int64>;
  pinned: Nullable<boolean>;
  dueOn: Nullable<Temporal.Date>;
  remindAt: Nullable<Temporal.DateTime>;
  tags: Nullable<string[]>;
  data: Nullable<Generic.JSON>;
}

// What a caller sets to make a card.
@source(Card)
export abstract class CreateCardInput {
  title: Validate<string, { minLength: 1; maxLength: 40 }>;
  note: Nullable<Validate<string, { maxLength: 20 }>>;
}

// What a caller may change of a card: null clears each column that may be
// null, and the other two refuse one.
@source(Card)
export abstract class UpdateCardInput {
  title: Nullable<Validate<string, { minLength: 1; maxLength: 40 }>>;
  priority: Nullable<Generic.Int64>;
  parentId: Nullable<Identity.UUID>;
  note: Nullable<Validate<string, { maxLength: 20 }>>;
  @decrypted
  passcode: Nullable<string>;
  body: Nullable<RichText>;
  stage: Nullable<CardStage>;
  estimate: Nullable<number>;
  points: Nullable<Validate<Generic.Int64, { min: 0 }>>;
  pinned: Nullable<boolean>;
  dueOn: Nullable<Temporal.Date>;
  remindAt: Nullable<Temporal.DateTime>;
  tags: Nullable<Validate<string[], { listMax: 3 }>>;
  data: Nullable<Generic.JSON>;
}

// What a caller may set of a deleted card as it restores it.
@source(Card)
export abstract class RestoreCardInput {
  title: Nullable<Validate<string, { minLength: 1; maxLength: 40 }>>;
  parentId: Nullable<Identity.UUID>;
  note: Nullable<Validate<string, { maxLength: 20 }>>;
}

// Where a card is: the body of a move and its answer. A class an operation
// answers holds no null apart from absent.
@source(Card)
export abstract class CardPlace {
  parentId: Nullable<Identity.UUID>;
  note: Nullable<string>;
}

// A sticker as its readers see it.
@source(Sticker)
export abstract class StickerView {
  id: Identity.UUID;
  label: Nullable<string>;
  color: Nullable<string>;
}

// What a caller sets to make a sticker, and what one may change of it.
@source(Sticker)
export abstract class StickerInput {
  label: Nullable<string>;
  color: Nullable<string>;
}

// A memo as its readers see it.
@source(Memo)
export abstract class MemoView {
  id: Identity.UUID;
  title: string;
  code: Nullable<string>;
  body: Nullable<RichText>;
  link: Nullable<string>;
  data: Nullable<Generic.JSON>;
}

// What a caller sets to make a memo, and what one may change of it, so a new
// memo may come without the title its row needs. Its own check asks for more
// than the table's do, so no database answers for it.
@check<MemoInput>({
  name: "whole",
  when: { anyOf: [{ code: { isNull: false } }, { link: { isNull: false } }] },
  require: { body: { isNull: false }, data: { isNull: false } },
  message: "Write the body and the data too."
})
@source(Memo)
export abstract class MemoInput {
  title: Nullable<string>;
  code: Nullable<string>;
  body: Nullable<RichText>;
  link: Nullable<string>;
  data: Nullable<Generic.JSON>;
}

// A tag as its readers see it.
@source(Tag)
export abstract class TagView {
  slug: string;
  title: string;
  stage: CardStage;
  color: string;
  weight: number;
  shade: string;
}

// What a caller may send of a new tag. A request may leave any member out. The
// row needs each, and the body declares the default of the last three.
@source(Tag)
export abstract class CreateTagInput {
  slug: Nullable<string>;
  title: Nullable<Validate<string, { minLength: 1 }>>;
  stage: Nullable<CardStage>;
  color: Nullable<Default<string, "red">>;
  weight: Nullable<Default<number, 1>>;
  shade: Nullable<Default<string, "dark">>;
}

// The same of a tag whose key the path holds.
@source(Tag)
export abstract class PutTagInput {
  title: Nullable<Validate<string, { minLength: 1 }>>;
  stage: Nullable<CardStage>;
  color: Nullable<Default<string, "red">>;
  weight: Nullable<Default<number, 1>>;
  shade: Nullable<Default<string, "dark">>;
}

export class Cards extends Authenticated {
  @rest(HttpMethod.GET, "cards/{id}")
  @tableOperation()
  getCard(id: Identity.UUID): CardView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "cards")
  @tableOperation()
  createCard(input: CreateCardInput): CardView {
    throw new Error("schema declaration only");
  }

  // Changes a card, or up to a hundred of them.
  @rest(HttpMethod.PATCH, "cards/{id}")
  @tableOperation({ batch: true })
  updateCard(id: Identity.UUID, input: UpdateCardInput): CardView {
    throw new Error("schema declaration only");
  }

  // Changes where a card is, and answers where it is.
  @rest(HttpMethod.PATCH, "cards/{id}/place")
  @tableOperation()
  moveCard(id: Identity.UUID, input: CardPlace): CardPlace {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.DELETE, "cards/{id}")
  @tableOperation()
  deleteCard(id: Identity.UUID): CardView {
    throw new Error("schema declaration only");
  }

  // Brings a deleted card back, to another place or with another note.
  @rest(HttpMethod.POST, "cards/{id}/restore")
  @tableOperation()
  restoreCard(id: Identity.UUID, input: RestoreCardInput): CardView {
    throw new Error("schema declaration only");
  }
}

export class Stickers extends Authenticated {
  @rest(HttpMethod.POST, "stickers")
  @tableOperation()
  createSticker(input: StickerInput): StickerView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "stickers/{id}")
  @tableOperation()
  updateSticker(id: Identity.UUID, input: StickerInput): StickerView {
    throw new Error("schema declaration only");
  }
}

export class Memos extends Authenticated {
  @rest(HttpMethod.GET, "memos")
  @paginated()
  @tableOperation()
  listMemos(): MemoView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "memos")
  @tableOperation()
  createMemo(input: MemoInput): MemoView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "memos/{id}")
  @tableOperation()
  updateMemo(id: Identity.UUID, input: MemoInput): MemoView {
    throw new Error("schema declaration only");
  }

  // Writes the memo of a key whole, or makes it.
  @rest(HttpMethod.PUT, "memos/{id}")
  @tableOperation()
  putMemo(id: Identity.UUID, input: MemoInput): MemoView {
    throw new Error("schema declaration only");
  }
}

export class Tags extends Authenticated {
  @rest(HttpMethod.GET, "tags/{slug}")
  @tableOperation()
  getTag(slug: string): TagView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "tags")
  @tableOperation()
  createTag(input: CreateTagInput): TagView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PUT, "tags/{slug}")
  @tableOperation()
  putTag(slug: string, input: PutTagInput): TagView {
    throw new Error("schema declaration only");
  }
}
