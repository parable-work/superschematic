import { HttpMethod, auth, rest, userAdministration, userSessions } from "@superschematic/api";

// The project signs people in itself and issues their sessions, so no
// route here takes a password.
@userSessions({ passwords: false, apiKeys: true })
export class Account {}

// Manages users, who have no password, roles and the grants between them.
@userAdministration()
export class AccountAdmin {}

// A greeting for the signed-in user.
export abstract class Greeting {
  message: string;
}

// An operation the project implements.
export class GreetingQueries {
  @auth
  @rest(HttpMethod.GET, "greeting")
  greet(): Greeting {
    throw new Error("schema declaration only");
  }
}
