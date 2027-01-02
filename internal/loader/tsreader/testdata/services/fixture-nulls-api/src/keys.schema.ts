import { Secret } from "@superschematic/schema";
import { envVars } from "@superschematic/schema-config";

// The keys a card's passcode is sealed with.
@envVars
export abstract class CardKeys {
  CARD_FIELD_KEYS: Secret<string>;
}
