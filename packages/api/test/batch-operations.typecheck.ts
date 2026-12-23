// The routes an operation adds beside its own: a batch of an update, a
// delete, a restore or a behavior's operation (#819), and an export of a
// list (#820), which may be one of the deleted rows (#1360).
import { HttpMethod, behaviorOperations, paginated, rest, tableOperation } from "@superschematic/api";

declare abstract class BatchOpView {
  id: string;
}

export class BatchOpOperations {
  @rest(HttpMethod.PATCH, "rows/{id}")
  @tableOperation({ batch: true })
  updateRow(id: string): BatchOpView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.DELETE, "rows/{id}")
  @tableOperation({ by: ["ownerId"], batch: { max: 20 } })
  deleteRow(id: string): BatchOpView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "rows")
  @paginated()
  @tableOperation({ export: true })
  listRows(): BatchOpView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "rows/{id}/restore")
  @tableOperation({ batch: true })
  restoreRow(id: string): BatchOpView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "trash")
  @paginated()
  @tableOperation({ by: ["ownerId"], deleted: true, export: true })
  listDeletedRows(): BatchOpView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "live")
  @paginated()
  // @ts-expect-error deleted is true or left out
  @tableOperation({ deleted: false })
  listLiveRows(): BatchOpView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "rows/{id}/a")
  // @ts-expect-error batch is true or its max, never false
  @tableOperation({ batch: false })
  updateA(id: string): BatchOpView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "rows/{id}/b")
  // @ts-expect-error batch names its max alone
  @tableOperation({ batch: { limit: 20 } })
  updateB(id: string): BatchOpView {
    throw new Error("schema declaration only");
  }
}

@behaviorOperations(BatchOpView, { batch: { "status.transition": { max: 3 }, statusHold: true } })
export abstract class BatchOpActions {}

// @ts-expect-error each operation's batch is true or its max
@behaviorOperations(BatchOpView, { batch: { "status.transition": 3 } })
export abstract class BatchOpWrong {}
