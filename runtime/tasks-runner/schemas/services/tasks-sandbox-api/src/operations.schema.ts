import { Generic } from "superscalar";
import { Nullable } from "@superschematic/schema";
import {
  HttpMethod,
  QueryParam,
  httpBinaryStream,
  manualRouteRegistration,
  paginated,
  publicRoute,
  rest
} from "@superschematic/api";
import {
  CapabilitiesView,
  CompleteTransferInput,
  CreatePodInput,
  CreateTemplateInput,
  CreateTransferInput,
  ExecutionStreamSummary,
  ExecutionView,
  FileContentView,
  PodAcceptedView,
  PodTerminationView,
  PodView,
  StartExecutionInput,
  TemplateView,
  TransferContentSummary,
  TransferView,
  WriteFileInput
} from "./types.schema";

export class Discovery {
  @rest(HttpMethod.GET, "v1/capabilities")
  @publicRoute
  getCapabilities(): CapabilitiesView {
    throw new Error("schema declaration only");
  }
}

export class Templates {
  @rest(HttpMethod.GET, "v1/templates")
  @publicRoute
  @paginated()
  listTemplates(): TemplateView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "v1/templates")
  @publicRoute
  createTemplate(input: CreateTemplateInput): TemplateView {
    throw new Error("schema declaration only");
  }
}

export class Pods {
  @rest(HttpMethod.POST, "v1/pods")
  @publicRoute
  createPod(input: CreatePodInput): PodAcceptedView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "v1/pods/{id}")
  @publicRoute
  getPod(id: string): PodView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.DELETE, "v1/pods/{id}")
  @publicRoute
  deletePod(id: string): PodTerminationView {
    throw new Error("schema declaration only");
  }
}

export class Executions {
  @rest(HttpMethod.POST, "v1/pods/{podId}/executions")
  @publicRoute
  startExecution(podId: string, input: StartExecutionInput): ExecutionView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "v1/pods/{podId}/executions/{executionId}")
  @publicRoute
  getExecution(podId: string, executionId: string): ExecutionView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "v1/pods/{podId}/executions/{executionId}/events")
  @publicRoute
  @manualRouteRegistration
  @httpBinaryStream({ contentType: "text/event-stream", responseHeaders: ["X-Last-Event-Seq"] })
  streamExecutionEvents(
    podId: string,
    executionId: string,
    cursor: QueryParam<Nullable<Generic.Int64>>,
    follow: QueryParam<Nullable<boolean>>
  ): ExecutionStreamSummary {
    throw new Error("schema declaration only");
  }
}

export class Files {
  @rest(HttpMethod.GET, "v1/pods/{podId}/files")
  @publicRoute
  readFile(podId: string, path: QueryParam<string>): FileContentView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PUT, "v1/pods/{podId}/files")
  @publicRoute
  writeFile(podId: string, input: WriteFileInput): FileContentView {
    throw new Error("schema declaration only");
  }
}

export class Transfers {
  @rest(HttpMethod.POST, "v1/pods/{podId}/transfers")
  @publicRoute
  createTransfer(podId: string, input: CreateTransferInput): TransferView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PUT, "v1/pods/{podId}/transfers/{transferId}/content")
  @publicRoute
  @manualRouteRegistration
  uploadTransferContent(podId: string, transferId: string): TransferContentSummary {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "v1/pods/{podId}/transfers/{transferId}/content")
  @publicRoute
  @manualRouteRegistration
  @httpBinaryStream({ contentType: "application/octet-stream" })
  downloadTransferContent(podId: string, transferId: string): TransferContentSummary {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "v1/pods/{podId}/transfers/{transferId}/complete")
  @publicRoute
  completeTransfer(
    podId: string,
    transferId: string,
    input: CompleteTransferInput
  ): TransferView {
    throw new Error("schema declaration only");
  }
}
