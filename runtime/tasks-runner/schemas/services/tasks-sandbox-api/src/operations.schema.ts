import { Generic } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import {
  HttpMethod,
  QueryParam,
  bodyLimit,
  httpBinaryStream,
  manualRouteRegistration,
  paginated,
  publicRoute,
  rest,
  timeout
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
  @timeout({ seconds: 15 })
  getCapabilities(): CapabilitiesView {
    throw new Error("schema declaration only");
  }
}

export class Templates {
  @rest(HttpMethod.GET, "v1/templates")
  @publicRoute
  @paginated()
  @timeout({ seconds: 30 })
  listTemplates(): TemplateView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "v1/templates")
  @publicRoute
  @bodyLimit({ megabytes: 1 })
  @timeout({ seconds: 30 })
  createTemplate(input: CreateTemplateInput): TemplateView {
    throw new Error("schema declaration only");
  }
}

export class Pods {
  @rest(HttpMethod.POST, "v1/pods")
  @publicRoute
  @bodyLimit({ megabytes: 1 })
  @timeout({ seconds: 60 })
  createPod(input: CreatePodInput): PodAcceptedView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "v1/pods/{id}")
  @publicRoute
  @timeout({ seconds: 30 })
  getPod(
    id: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>
  ): PodView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.DELETE, "v1/pods/{id}")
  @publicRoute
  @timeout({ seconds: 30 })
  deletePod(
    id: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>
  ): PodTerminationView {
    throw new Error("schema declaration only");
  }
}

export class Executions {
  @rest(HttpMethod.POST, "v1/pods/{podId}/executions")
  @publicRoute
  @bodyLimit({ megabytes: 1 })
  @timeout({ seconds: 60 })
  startExecution(
    podId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    input: StartExecutionInput
  ): ExecutionView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "v1/pods/{podId}/executions/{executionId}")
  @publicRoute
  @timeout({ seconds: 30 })
  getExecution(
    podId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    executionId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>
  ): ExecutionView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "v1/pods/{podId}/executions/{executionId}/events")
  @publicRoute
  @manualRouteRegistration
  @httpBinaryStream({ contentType: "text/event-stream", responseHeaders: ["X-Last-Event-Seq"] })
  streamExecutionEvents(
    podId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    executionId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    cursor: QueryParam<Nullable<Validate<Generic.Int64, { min: 0 }>>>,
    follow: QueryParam<Nullable<boolean>>
  ): ExecutionStreamSummary {
    throw new Error("schema declaration only");
  }
}

export class Files {
  @rest(HttpMethod.GET, "v1/pods/{podId}/files")
  @publicRoute
  @timeout({ seconds: 30 })
  readFile(
    podId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    path: QueryParam<
      Validate<
        string,
        {
          minLength: 1;
          maxLength: 1024;
          pattern: "^(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
        }
      >
    >
  ): FileContentView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PUT, "v1/pods/{podId}/files")
  @publicRoute
  @bodyLimit({ megabytes: 4 })
  @timeout({ seconds: 60 })
  writeFile(
    podId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    input: WriteFileInput
  ): FileContentView {
    throw new Error("schema declaration only");
  }
}

export class Transfers {
  @rest(HttpMethod.POST, "v1/pods/{podId}/transfers")
  @publicRoute
  @bodyLimit({ megabytes: 1 })
  @timeout({ seconds: 30 })
  createTransfer(
    podId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    input: CreateTransferInput
  ): TransferView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PUT, "v1/pods/{podId}/transfers/{transferId}/content")
  @publicRoute
  @manualRouteRegistration
  uploadTransferContent(
    podId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    transferId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>
  ): TransferContentSummary {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "v1/pods/{podId}/transfers/{transferId}/content")
  @publicRoute
  @manualRouteRegistration
  @httpBinaryStream({ contentType: "application/octet-stream" })
  downloadTransferContent(
    podId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    transferId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>
  ): TransferContentSummary {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "v1/pods/{podId}/transfers/{transferId}/complete")
  @publicRoute
  @bodyLimit({ megabytes: 1 })
  @timeout({ seconds: 30 })
  completeTransfer(
    podId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    transferId: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    input: CompleteTransferInput
  ): TransferView {
    throw new Error("schema declaration only");
  }
}
