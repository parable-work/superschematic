import { DeskApi } from "@desk/desk-api";
import { DeskWeb } from "@desk/desk-web";
import { environment, stack } from "@superschematic/stack";

// origins: the site's own address serves desk-api under /api/desk-api, in
// `stack dev` and on a deploy alike. So the session is a cookie no script
// reads, and there is no CORS, no trusted origin and no proxy to write.
@stack({ deploy: [DeskApi, DeskWeb], origins: [{ site: DeskWeb, apis: [DeskApi] }] })
export abstract class Desk {}

// This machine, with `superschematic stack dev schemas/services/desk-stack`.
// scripts/old-helpdesk.ts stands in for the helpdesk the job imports from.
// Its schedule is off here, since the stand-in is not always running:
// `superschematic stack run Dev desk-api-import-helpdesk` runs the job.
@environment({
  target: "local",
  settings: [
    { of: DeskApi, env: { HELPDESK_EXPORT_URL: "http://127.0.0.1:4391/export.json" } },
    { of: DeskApi, job: "ImportHelpdesk", enabled: false }
  ]
})
export abstract class Dev {}
