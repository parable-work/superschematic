import { Nullable, Secret } from "@superschematic/schema";
import { envVars, providers } from "@superschematic/schema-config";

@envVars
@providers({ CHANNEL: "channel" })
export abstract class IssuesApiConfig {
  CHANNEL: string;

  // The keys of the endpoints' signing secrets: 32 bytes in base64.
  ISSUES_FIELD_KEYS: Secret<string>;

  // Which targets a URL may name beside public https ones. The runtime reads
  // both; they are here so that an environment may set them. Dev does, since
  // its other system is on this machine. Leave them out of a deploy.
  MCP_WEBHOOK_ALLOW_CIDRS: Nullable<string>;
  MCP_WEBHOOK_ALLOW_HTTP: Nullable<string>;
}
