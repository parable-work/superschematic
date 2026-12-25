import { Identity } from "superscalar";
import { Authenticated, HttpMethod, auth, behaviorOperations, behaviorWorker, rest, rowFeatureOperations, source, subscribable, tableOperation, worker } from "@superschematic/api";
import { Memo, MemoMentions, NoticeWork, Page, PageMentions } from "@schemas/fixture-pl-rust-written-db";

@source(Page)
export abstract class PageView {
  id: Identity.UUID;
  title: string;
}

// A page, and the page again at each change: a link's stream ends with the
// link.
export class Pages extends Authenticated {
  @rest(HttpMethod.GET, "pages/{id}")
  @tableOperation()
  @subscribable()
  getPage(id: Identity.UUID): PageView {
    throw new Error("schema declaration only");
  }
}

// The page's draft, whose edits say whom they mentioned who may not read it,
// one page's at a time or several pages' at once.
@behaviorOperations(Page, { batch: { "collaborative.editDocument": true } })
@auth
export abstract class PageActions {}

@behaviorOperations(Memo)
@auth
export abstract class MemoActions {}

@behaviorWorker(Memo)
export abstract class MemoLeases {}

// The people a page mentions, with who of them reads it.
@rowFeatureOperations(Page)
@auth
export abstract class PageFeatures {}

// The queues of new mentions (#1348): the generated workers hand each message
// to the notifier, and the implementation has no method for them.
@worker({ queue: PageMentions })
export abstract class TellOfPages {}

@worker({ queue: MemoMentions })
export abstract class TellOfMemos {}

@worker({ queue: NoticeWork })
export abstract class Notify {}
