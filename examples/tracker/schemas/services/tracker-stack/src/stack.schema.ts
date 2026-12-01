import { environment, stack } from "@superschematic/stack";
import { TrackerApi } from "@tracker/tracker-api";

// Written by superschematic stack init. It deploys every API and site of the
// tree, and the databases and buckets they reach come with them.
// It exposes each API an end user or a third party calls, one with an
// operation that is not @requireService, and each API a site calls; only
// other servers reach the rest.
@stack({ deploy: [TrackerApi], expose: [TrackerApi] })
export abstract class Tracker {}

// This machine: superschematic stack dev runs each database and bucket in a
// container and each server as a process, and derives every connection.
// Mail goes through the stub relay, which reaches no mailbox, and a file's
// text is read by the text-files processor.
@environment({ target: "local", settings: [{ of: TrackerApi, env: { MAIL: "stub-mail", PREVIEWS: "text-files" } }] })
export abstract class Dev {}
