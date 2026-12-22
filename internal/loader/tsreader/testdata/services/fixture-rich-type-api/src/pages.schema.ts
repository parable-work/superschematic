import { Identity } from "superscalar";
import { RichText } from "@superschematic/schema";
import { Authenticated, HttpMethod, paginated, rest, source, tableOperation } from "@superschematic/api";
import { InvoiceCard, Memo, Panel, SharedPage } from "@schemas/fixture-rich-type-db";

// A memo as its table holds it. RichText alone has its column's blocks.
@source(Memo)
export abstract class MemoView {
  id: Identity.UUID;
  title: string;
  body: RichText;
  summary?: RichText;
}

@source(Memo)
export abstract class CreateMemoInput {
  title: string;
  body: RichText<{ blocks: [InvoiceCard, Panel] }>;
  summary?: RichText;
}

@source(Memo)
export abstract class UpdateMemoInput {
  title?: string;
  body?: RichText;
  summary?: RichText;
}

@source(SharedPage)
export abstract class SharedPageView {
  id: Identity.UUID;
  title: string;
  body?: RichText;
}

export class Memos extends Authenticated {
  @rest(HttpMethod.GET, "memos")
  @paginated()
  @tableOperation()
  listMemos(): MemoView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "memos/{id}")
  @tableOperation()
  getMemo(id: Identity.UUID): MemoView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "memos")
  @tableOperation()
  createMemo(input: CreateMemoInput): MemoView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "memos/{id}")
  @tableOperation()
  updateMemo(id: Identity.UUID, input: UpdateMemoInput): MemoView {
    throw new Error("schema declaration only");
  }
}

export class SharedPages extends Authenticated {
  @rest(HttpMethod.GET, "shared-pages/{id}")
  @tableOperation()
  getSharedPage(id: Identity.UUID): SharedPageView {
    throw new Error("schema declaration only");
  }
}
