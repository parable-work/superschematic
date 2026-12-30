import { IssuesApi } from "@issues/issues-api";
import { environment, stack } from "@superschematic/stack";

@stack({ deploy: [IssuesApi] })
export abstract class Issues {}

// This machine, with `superschematic stack dev schemas/services/issues-stack`.
// scripts/other-system.ts listens on this machine over plain http, which the
// webhook target policy refuses unless an environment allows it. A deploy
// leaves both variables out: a URL is then a public https one.
@environment({
  target: "local",
  settings: [
    {
      of: IssuesApi,
      port: 8080,
      env: {
        CHANNEL: "stub-relay",
        MCP_WEBHOOK_ALLOW_CIDRS: "127.0.0.1/32",
        MCP_WEBHOOK_ALLOW_HTTP: "true"
      }
    }
  ]
})
export abstract class Dev {}
