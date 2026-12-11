import { File } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import { HttpMethod, QueryParam, bodyLimit, publicRoute, rest, timeout } from "@superschematic/api";
import {
  AppendCheckLogInput,
  AppendCheckLogResult,
  CheckClaim,
  CheckHeartbeatInput,
  CheckHeartbeatResult,
  CheckLogView,
  CheckOutputListView,
  CheckView,
  ClaimCheckInput,
  RegisterRunnerInput,
  ReportCheckInput,
  ReportPlanInput,
  ReportPlanResult,
  RunnerListView,
  RunnerView
} from "./types.schema";

export class Runners {
  @rest(HttpMethod.POST, "runners/register")
  @publicRoute
  @bodyLimit({ megabytes: 1 })
  @timeout({ seconds: 30 })
  registerRunner(input: RegisterRunnerInput): RunnerView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "runners")
  @publicRoute
  @timeout({ seconds: 30 })
  listRunners(): RunnerListView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "runners/{id}/heartbeat")
  @publicRoute
  @bodyLimit({ megabytes: 1 })
  @timeout({ seconds: 15 })
  heartbeatRunner(
    id: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>
  ): RunnerView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "runners/{id}/retire")
  @publicRoute
  @bodyLimit({ megabytes: 1 })
  @timeout({ seconds: 30 })
  retireRunner(
    id: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>
  ): RunnerView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "runners/claim")
  @publicRoute
  @bodyLimit({ megabytes: 1 })
  @timeout({ seconds: 30 })
  claimCheck(input: ClaimCheckInput): Nullable<CheckClaim> {
    throw new Error("schema declaration only");
  }
}

export class Checks {
  @rest(HttpMethod.POST, "checks/{id}/heartbeat")
  @publicRoute
  @bodyLimit({ megabytes: 1 })
  @timeout({ seconds: 15 })
  heartbeatCheck(
    id: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    input: CheckHeartbeatInput
  ): CheckHeartbeatResult {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "checks/{id}/plan")
  @publicRoute
  @bodyLimit({ megabytes: 8 })
  @timeout({ seconds: 60 })
  reportPlan(
    id: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    input: ReportPlanInput
  ): ReportPlanResult {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "checks/{id}/report")
  @publicRoute
  @bodyLimit({ megabytes: 4 })
  @timeout({ seconds: 60 })
  reportCheck(
    id: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    input: ReportCheckInput
  ): CheckView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "checks/{id}/outputs")
  @publicRoute
  @timeout({ seconds: 30 })
  listCheckOutputs(
    id: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>
  ): CheckOutputListView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "checks/{id}/log")
  @publicRoute
  @bodyLimit({ megabytes: 1 })
  @timeout({ seconds: 30 })
  appendCheckLog(
    id: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    input: AppendCheckLogInput
  ): AppendCheckLogResult {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "checks/{id}/log")
  @publicRoute
  @timeout({ seconds: 30 })
  readCheckLog(
    id: Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    offset: QueryParam<Nullable<File.SizeBytes>>,
    limit: QueryParam<Nullable<Validate<File.SizeBytes, { min: 1; max: 1048576 }>>>
  ): CheckLogView {
    throw new Error("schema declaration only");
  }
}
