import { Generic } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { HttpMethod, QueryParam, publicRoute, rest } from "@superschematic/api";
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
  registerRunner(input: RegisterRunnerInput): RunnerView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "runners")
  @publicRoute
  listRunners(): RunnerListView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "runners/{id}/heartbeat")
  @publicRoute
  heartbeatRunner(id: string): RunnerView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "runners/{id}/retire")
  @publicRoute
  retireRunner(id: string): RunnerView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "runners/claim")
  @publicRoute
  claimCheck(input: ClaimCheckInput): Nullable<CheckClaim> {
    throw new Error("schema declaration only");
  }
}

export class Checks {
  @rest(HttpMethod.POST, "checks/{id}/heartbeat")
  @publicRoute
  heartbeatCheck(id: string, input: CheckHeartbeatInput): CheckHeartbeatResult {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "checks/{id}/plan")
  @publicRoute
  reportPlan(id: string, input: ReportPlanInput): ReportPlanResult {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "checks/{id}/report")
  @publicRoute
  reportCheck(id: string, input: ReportCheckInput): CheckView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "checks/{id}/outputs")
  @publicRoute
  listCheckOutputs(id: string): CheckOutputListView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "checks/{id}/log")
  @publicRoute
  appendCheckLog(id: string, input: AppendCheckLogInput): AppendCheckLogResult {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "checks/{id}/log")
  @publicRoute
  readCheckLog(
    id: string,
    offset: QueryParam<Nullable<Generic.Int64>>,
    limit: QueryParam<Nullable<Generic.Int64>>
  ): CheckLogView {
    throw new Error("schema declaration only");
  }
}
