import type { UserDirectory } from './directory.js';
import type { DirectoryMembersChange, DirectoryTeam, DirectoryTeamFilter, DirectoryUser, DirectoryUserFilter } from './directorystore.js';
import { NoTenantError } from '../tenancy.js';
import { IdentityStoreError } from './store.js';

/*
SCIM 2.0 (RFC 7643, RFC 7644) over the users and teams an issuer's directory
keeps (#1323). ScimServer answers a request that carried the secret; the
transport's half, the secret and the bytes, is scim-hono.ts's. The Rust
runtime's identity::scim answers the same, which
runtime/http/testdata/scim_parity.json holds both to.

A User is a user of the directory's: userName the login, externalId the
subject their tokens carry, displayName the name, and active whether they
may sign in. A Group is a team of the directory's: displayName its name,
externalId the issuer's id of it, and members users and other groups of the
directory's. An attribute of RFC 7643 that has no column here, an email or
a title, is passed over wherever a request may write it, so an issuer's
default mapping needs no change; Schemas lists the ones that are kept.
*/

export const SCIM_PATH = '/scim/v2';

export const SCIM_USER_SCHEMA = 'urn:ietf:params:scim:schemas:core:2.0:User';
export const SCIM_GROUP_SCHEMA = 'urn:ietf:params:scim:schemas:core:2.0:Group';
const SCHEMA_SCHEMA = 'urn:ietf:params:scim:schemas:core:2.0:Schema';
const RESOURCE_TYPE_SCHEMA = 'urn:ietf:params:scim:schemas:core:2.0:ResourceType';
const CONFIG_SCHEMA = 'urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig';
const LIST_SCHEMA = 'urn:ietf:params:scim:api:messages:2.0:ListResponse';
const ERROR_SCHEMA = 'urn:ietf:params:scim:api:messages:2.0:Error';

/** The resources of a page when the request names no count, and the most it may. */
export const SCIM_DEFAULT_COUNT = 100;
export const SCIM_MAX_COUNT = 200;

export type ScimMethod = 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE';

/** A request under SCIM_PATH. */
export interface ScimRequest {
  readonly method: ScimMethod;
  /** The endpoint, such as Users, and the id after it, when the path has one. */
  readonly endpoint: string;
  readonly id?: string;
  readonly query: URLSearchParams;
  /** The body, as text; undefined for one that is not UTF-8. */
  readonly body?: string;
  /** The API's public base, which a resource's location is under. */
  readonly base: string;
}

/** An answer: a JSON body, or null for none. */
export interface ScimAnswer {
  readonly status: number;
  readonly body: Record<string, unknown> | null;
  readonly headers?: Record<string, string>;
}

type ScimType = 'invalidFilter' | 'uniqueness' | 'mutability' | 'invalidSyntax' | 'invalidPath' | 'noTarget' | 'invalidValue';

/** A refusal, which is the answer's error body (RFC 7644, section 3.12). */
class ScimError extends Error {
  constructor(
    readonly status: number,
    detail: string,
    readonly scimType?: ScimType
  ) {
    super(detail);
  }
}

/** The error body of a status. */
export function scimError(status: number, detail: string, scimType?: string): ScimAnswer {
  return { status, body: { schemas: [ERROR_SCHEMA], status: String(status), ...(scimType === undefined ? {} : { scimType }), detail } };
}

type Json = Record<string, unknown>;

const isObject = (value: unknown): value is Json => typeof value === 'object' && value !== null && !Array.isArray(value);

/** Whether a value says an attribute has none (RFC 7643, section 2.5). */
const unassigned = (value: unknown): boolean => value === null || value === undefined || value === '' || (Array.isArray(value) && value.length === 0);

/** What a request changes of a user: an attribute left out is undefined, and one it unassigns null. */
interface UserAttributes {
  userName?: string | null;
  externalId?: string | null;
  active?: boolean | null;
  displayName?: string | null;
  formatted?: string | null;
  givenName?: string | null;
  familyName?: string | null;
}

/** What a request changes of a group. members holds what its operations come to, in order. */
interface GroupAttributes {
  displayName?: string | null;
  externalId?: string | null;
  members?: { replace?: string[]; add: string[]; remove: string[] };
}

/** An attribute a path names: its name and its sub-attribute's in lower case, and the filter between brackets. */
interface AttributePath {
  readonly name: string;
  readonly sub?: string;
  readonly filter?: string;
  /** False for an attribute of a schema extension, which none here is kept from. */
  readonly core: boolean;
}

const ATTRIBUTE_NAME = /^[A-Za-z$][A-Za-z0-9_$-]*$/u;

/** Reads `name`, `name.sub`, `name[filter]` and `name[filter].sub`, each after a schema's URN or not; undefined for text that is none. */
function parsePath(text: string, schema: string): AttributePath | undefined {
  const trimmed = text.trim();
  const open = trimmed.indexOf('[');
  let head = trimmed;
  let filter: string | undefined;
  let tail = '';
  if (open >= 0) {
    const close = trimmed.lastIndexOf(']');
    if (close < open) return undefined;
    head = trimmed.slice(0, open);
    filter = trimmed.slice(open + 1, close);
    tail = trimmed.slice(close + 1);
    if (tail !== '' && !tail.startsWith('.')) return undefined;
  }
  const colon = head.lastIndexOf(':');
  const urn = colon < 0 ? undefined : head.slice(0, colon).toLowerCase();
  if (urn !== undefined && !urn.startsWith('urn:')) return undefined;
  const parts = (head.slice(colon + 1) + tail).split('.');
  // A path that is an extension's URN alone names the extension's whole
  // object; it splits at its version, and is no attribute here either way.
  const core = urn === undefined || urn === schema.toLowerCase();
  if (parts.length > 2 || !parts.every(part => ATTRIBUTE_NAME.test(part))) return undefined;
  return { name: parts[0]!.toLowerCase(), core, ...(parts[1] === undefined ? {} : { sub: parts[1].toLowerCase() }), ...(filter === undefined ? {} : { filter }) };
}

/** `attribute eq "value"`, the one comparison the filters here take; undefined for any other. */
function parseEquals(text: string, schema: string): { readonly attribute: string; readonly value: string } | undefined {
  const match = /^\s*(\S+)\s+eq\s+(".*")\s*$/isu.exec(text);
  if (!match) return undefined;
  let value: unknown;
  try {
    value = JSON.parse(match[2]!);
  } catch {
    return undefined;
  }
  const path = parsePath(match[1]!, schema);
  if (!path || !path.core || path.filter !== undefined || typeof value !== 'string') return undefined;
  return { attribute: path.sub === undefined ? path.name : `${path.name}.${path.sub}`, value };
}

function textOf(value: unknown, attribute: string): string | null {
  if (unassigned(value)) return null;
  if (typeof value !== 'string') throw new ScimError(400, `${attribute} must be a string`, 'invalidValue');
  if (value.includes('\0')) throw new ScimError(400, `${attribute} holds a NUL`, 'invalidValue');
  return value.trim() === '' ? null : value;
}

/** A boolean, or the text of one, which some issuers send. */
function booleanOf(value: unknown, attribute: string): boolean | null {
  if (unassigned(value)) return null;
  if (typeof value === 'boolean') return value;
  if (typeof value === 'string' && value.toLowerCase() === 'true') return true;
  if (typeof value === 'string' && value.toLowerCase() === 'false') return false;
  throw new ScimError(400, `${attribute} must be true or false`, 'invalidValue');
}

/** The ids of a members value: a list of {value}, or one. */
function membersOf(value: unknown): string[] {
  if (unassigned(value)) return [];
  return (Array.isArray(value) ? value : [value]).map(member => {
    const id = isObject(member) ? textOf(member[keyOf(member, 'value') ?? 'value'], 'members.value') : null;
    if (id === null) throw new ScimError(400, 'each of members must have the value of a member, its id', 'invalidValue');
    return id;
  });
}

/** The key of object that is name in another case, which SCIM's attribute names have none of. */
function keyOf(object: Json, name: string): string | undefined {
  if (Object.hasOwn(object, name)) return name;
  const lower = name.toLowerCase();
  return Object.keys(object).find(key => key.toLowerCase() === lower);
}

const attributeOf = (object: Json, name: string): unknown => {
  const key = keyOf(object, name);
  return key === undefined ? undefined : object[key];
};

/** The attributes a client may not write, which a body may carry back and a path may not name. */
const READ_ONLY = new Set(['id', 'meta', 'schemas', 'groups']);

/** Writes one attribute of a user into changes. Attributes that are not kept are passed over. */
function setUserAttribute(changes: UserAttributes, path: AttributePath, value: unknown): void {
  if (!path.core || path.filter !== undefined) return;
  if (path.name === 'name') {
    if (path.sub === undefined) {
      if (value === null || !isObject(value)) return;
      for (const [key, inner] of Object.entries(value)) setUserAttribute(changes, { name: 'name', sub: key.toLowerCase(), core: true }, inner);
    } else if (path.sub === 'formatted') changes.formatted = textOf(value, 'name.formatted');
    else if (path.sub === 'givenname') changes.givenName = textOf(value, 'name.givenName');
    else if (path.sub === 'familyname') changes.familyName = textOf(value, 'name.familyName');
    return;
  }
  if (path.sub !== undefined) return;
  if (path.name === 'username') changes.userName = textOf(value, 'userName');
  else if (path.name === 'externalid') changes.externalId = textOf(value, 'externalId');
  else if (path.name === 'displayname') changes.displayName = textOf(value, 'displayName');
  else if (path.name === 'active') changes.active = booleanOf(value, 'active');
}

/** Writes one attribute of a group into changes, members by op. */
function setGroupAttribute(changes: GroupAttributes, path: AttributePath, value: unknown, op: 'add' | 'replace'): void {
  if (!path.core || path.filter !== undefined || path.sub !== undefined) return;
  if (path.name === 'displayname') changes.displayName = textOf(value, 'displayName');
  else if (path.name === 'externalid') changes.externalId = textOf(value, 'externalId');
  else if (path.name === 'members') changeMembers(changes, op, membersOf(value));
}

/** Applies one operation to a change of members, after the ones it holds. */
function changeMembers(changes: GroupAttributes, op: 'add' | 'replace' | 'remove', ids: readonly string[]): void {
  const members = (changes.members ??= { add: [], remove: [] });
  if (op === 'replace') {
    changes.members = { replace: [...ids], add: [], remove: [] };
    return;
  }
  const others = (list: readonly string[]) => list.filter(id => !ids.includes(id));
  if (op === 'add') {
    members.add = [...others(members.add), ...ids];
    members.remove = others(members.remove);
  } else {
    members.remove = [...others(members.remove), ...ids];
    members.add = others(members.add);
    if (members.replace) members.replace = others(members.replace);
  }
}

/** The attributes of a whole resource's body, or of a PATCH operation's with no path. */
function eachAttribute(body: Json, schema: string, visit: (path: AttributePath, value: unknown) => void): void {
  for (const [key, value] of Object.entries(body)) {
    const path = parsePath(key, schema);
    if (path && !READ_ONLY.has(path.name)) visit(path, value);
  }
}

/** What a request's name attributes come to: displayName, else name.formatted, else the given and family names; undefined when it has none of them. */
function userNameOf(changes: UserAttributes, whole: boolean): string | undefined {
  if (changes.displayName) return changes.displayName;
  if (changes.formatted) return changes.formatted;
  const { givenName: given, familyName: family } = changes;
  // A PATCH of one of the two leaves the other's value unknown.
  if (whole ? given || family : given && family) return [given, family].filter(Boolean).join(' ');
  return whole || changes.displayName === null ? '' : undefined;
}

interface Operation {
  readonly op: 'add' | 'replace' | 'remove';
  readonly path?: AttributePath;
  readonly value: unknown;
}

/** The operations of a PATCH body (RFC 7644, section 3.5.2). */
function operationsOf(body: Json, schema: string): Operation[] {
  const operations = attributeOf(body, 'Operations');
  if (!Array.isArray(operations) || operations.length === 0) throw new ScimError(400, 'a PATCH needs Operations, a list of at least one', 'invalidSyntax');
  return operations.map(operation => {
    if (!isObject(operation)) throw new ScimError(400, 'each of Operations must be an object', 'invalidSyntax');
    const named = attributeOf(operation, 'op');
    const op = typeof named === 'string' ? named.toLowerCase() : '';
    if (op !== 'add' && op !== 'replace' && op !== 'remove') throw new ScimError(400, 'op must be add, replace or remove', 'invalidSyntax');
    const text = attributeOf(operation, 'path');
    const value = attributeOf(operation, 'value');
    if (text === undefined || text === null || text === '') {
      if (op === 'remove') throw new ScimError(400, 'a remove needs a path', 'noTarget');
      if (!isObject(value)) throw new ScimError(400, `a ${op} without a path needs a value of attributes`, 'invalidValue');
      return { op, value };
    }
    const path = typeof text === 'string' ? parsePath(text, schema) : undefined;
    if (!path) throw new ScimError(400, `${JSON.stringify(text)} is not an attribute's path`, 'invalidPath');
    if (path.core && READ_ONLY.has(path.name)) throw new ScimError(400, `${path.name} is read-only`, 'mutability');
    return { op, path, value };
  });
}

/** Which top-level attributes an answer has (RFC 7644, section 3.9): those asked for, or all but those left out. id and schemas are always there. */
interface Projection {
  readonly named: boolean;
  has(attribute: string): boolean;
}

function projectionOf(query: URLSearchParams, schema: string): Projection {
  const names = (parameter: string) => {
    const text = queryValue(query, parameter);
    if (text === undefined || text.trim() === '') return undefined;
    return new Set(text.split(',').flatMap(name => parsePath(name, schema)?.name ?? []));
  };
  const attributes = names('attributes');
  const excluded = names('excludedAttributes');
  return {
    named: attributes !== undefined,
    has: attribute => {
      const name = attribute.toLowerCase();
      if (name === 'id' || name === 'schemas') return true;
      return attributes ? attributes.has(name) : !excluded?.has(name);
    },
  };
}

function queryValue(query: URLSearchParams, name: string): string | undefined {
  for (const [key, value] of query) if (key.toLowerCase() === name.toLowerCase()) return value;
  return undefined;
}

function integerOf(query: URLSearchParams, name: string, fallback: number): number {
  const text = queryValue(query, name);
  if (text === undefined || text === '') return fallback;
  if (!/^[+-]?\d{1,9}$/u.test(text)) throw new ScimError(400, `${name} must be an integer`, 'invalidValue');
  return Number(text);
}

/** The page a list request asks for. startIndex counts from 1, and a lower one is 1. */
function pageOf(query: URLSearchParams): { readonly offset: number; readonly limit: number } {
  return {
    offset: Math.max(integerOf(query, 'startIndex', 1), 1) - 1,
    limit: Math.min(Math.max(integerOf(query, 'count', SCIM_DEFAULT_COUNT), 0), SCIM_MAX_COUNT),
  };
}

function listAnswer(resources: readonly Json[], total: number, offset: number): ScimAnswer {
  return {
    status: 200,
    body: { schemas: [LIST_SCHEMA], totalResults: total, startIndex: offset + 1, itemsPerPage: resources.length, Resources: resources },
  };
}

function bodyOf(request: ScimRequest): Json {
  let body: unknown;
  try {
    body = JSON.parse(request.body ?? '');
  } catch {
    throw new ScimError(400, 'the body is not JSON', 'invalidSyntax');
  }
  if (!isObject(body)) throw new ScimError(400, 'the body is not a JSON object', 'invalidSyntax');
  return body;
}

const required = (attribute: string) => new ScimError(400, `${attribute} is required`, 'invalidValue');

/** Answers SCIM requests from a directory. */
export class ScimServer {
  constructor(private readonly directory: UserDirectory) {}

  /** The answer to request, which carried the secret. A failure that is no refusal of the request's is thrown. */
  async handle(request: ScimRequest): Promise<ScimAnswer> {
    try {
      return await this.route(request);
    } catch (error) {
      if (error instanceof ScimError) return scimError(error.status, error.message, error.scimType);
      if (error instanceof IdentityStoreError) {
        const detail = error.message.replace(/^identity: /u, '');
        switch (error.kind) {
          case 'not_found':
            return scimError(404, `${JSON.stringify(request.id ?? '')} is not in the directory here`);
          case 'login_taken':
            return scimError(409, "userName is another user's", 'uniqueness');
          case 'external_identity_taken':
            return scimError(409, "externalId is another user's", 'uniqueness');
          case 'team_taken':
            return scimError(409, detail, 'uniqueness');
          case 'team_in_use':
            return scimError(409, 'a row of the application holds the group, which cannot be deleted');
          case 'invalid_login':
          case 'invalid_name':
          case 'invalid_member':
            return scimError(400, detail, 'invalidValue');
        }
      }
      // The user's channel identity is a row of a tenant's table (#923).
      if (error instanceof NoTenantError) return scimError(403, 'Tenant context required');
      throw error;
    }
  }

  private route(request: ScimRequest): Promise<ScimAnswer> | ScimAnswer {
    const { method, endpoint, id } = request;
    if (endpoint === 'Users') return this.users(request);
    if (endpoint === 'Groups' && this.directory.hasTeams) return this.groups(request);
    const documents = this.documents(endpoint, request.base);
    if (!documents) return scimError(404, `no SCIM endpoint is named ${JSON.stringify(endpoint)}`);
    if (method !== 'GET') return scimError(405, `${endpoint} is read-only`);
    if (!Array.isArray(documents)) return id === undefined ? { status: 200, body: documents } : scimError(404, `${endpoint} has no resources`);
    if (id === undefined) return listAnswer(documents, documents.length, 0);
    const document = documents.find(document => document.id === id);
    return document ? { status: 200, body: document } : scimError(404, `${JSON.stringify(id)} is not one of ${endpoint}`);
  }

  // Users.

  private async users(request: ScimRequest): Promise<ScimAnswer> {
    const { method, id, query } = request;
    const projection = projectionOf(query, SCIM_USER_SCHEMA);
    const answer = (status: number, user: DirectoryUser): ScimAnswer => {
      const body = this.userResource(user, request.base, projection);
      return { status, body, ...(status === 201 ? { headers: { location: locationOf(request.base, 'Users', user.id) } } : {}) };
    };
    if (id === undefined) {
      if (method === 'GET') {
        const page = pageOf(query);
        const { total, items } = await this.directory.listUsers(page, this.userFilter(query));
        return listAnswer(
          items.map(user => this.userResource(user, request.base, projection)),
          total,
          page.offset
        );
      }
      if (method !== 'POST') return scimError(405, `Users takes no ${method}`);
      const changes = this.userAttributes(bodyOf(request));
      if (!changes.userName) throw required('userName');
      if (!changes.externalId) throw new ScimError(400, "externalId is required: it is the subject the issuer's tokens name the user by", 'invalidValue');
      const user = await this.directory.createUser({
        subject: changes.externalId,
        login: changes.userName,
        name: userNameOf(changes, true),
        active: changes.active ?? true,
      });
      return answer(201, user);
    }
    if (method === 'GET') return answer(200, await this.directory.getUser(id));
    if (method === 'DELETE') {
      await this.directory.removeUser(id);
      return { status: 204, body: null };
    }
    if (method === 'PUT') {
      const changes = this.userAttributes(bodyOf(request));
      if (!changes.userName) throw required('userName');
      // What identifies the user and what lets them in stay as they are
      // when the body leaves them out.
      const user = await this.directory.updateUser(id, {
        login: changes.userName,
        name: userNameOf(changes, true),
        ...(changes.externalId ? { subject: changes.externalId } : {}),
        ...(typeof changes.active === 'boolean' ? { active: changes.active } : {}),
      });
      return answer(200, user);
    }
    if (method !== 'PATCH') return scimError(405, `a User takes no ${method}`);
    const changes: UserAttributes = {};
    for (const { op, path, value } of operationsOf(bodyOf(request), SCIM_USER_SCHEMA)) {
      if (!path) eachAttribute(value as Json, SCIM_USER_SCHEMA, (attribute, inner) => setUserAttribute(changes, attribute, inner));
      else setUserAttribute(changes, path, op === 'remove' ? null : value);
    }
    for (const attribute of ['userName', 'externalId', 'active'] as const) {
      if (changes[attribute] === null) throw new ScimError(400, `${attribute} may not be removed`, 'mutability');
    }
    const name = userNameOf(changes, false);
    const user = await this.directory.updateUser(id, {
      ...(changes.userName ? { login: changes.userName } : {}),
      ...(changes.externalId ? { subject: changes.externalId } : {}),
      ...(typeof changes.active === 'boolean' ? { active: changes.active } : {}),
      ...(name === undefined ? {} : { name }),
    });
    return answer(200, user);
  }

  private userAttributes(body: Json): UserAttributes {
    const changes: UserAttributes = {};
    eachAttribute(body, SCIM_USER_SCHEMA, (path, value) => setUserAttribute(changes, path, value));
    return changes;
  }

  private userFilter(query: URLSearchParams): DirectoryUserFilter | undefined {
    const text = queryValue(query, 'filter');
    if (text === undefined || text === '') return undefined;
    const filter = parseEquals(text, SCIM_USER_SCHEMA);
    const by = { username: 'login', externalid: 'subject', displayname: 'name', id: 'id' } as const;
    if (!filter || !Object.hasOwn(by, filter.attribute)) {
      throw new ScimError(400, 'a filter of Users is userName, externalId, displayName or id, eq, and a string', 'invalidFilter');
    }
    return { by: by[filter.attribute as keyof typeof by], value: filter.value };
  }

  private userResource(user: DirectoryUser, base: string, projection: Projection): Json {
    return project(projection, {
      schemas: [SCIM_USER_SCHEMA],
      id: user.id,
      externalId: user.subject,
      userName: user.login,
      displayName: user.name,
      active: user.active,
      meta: { resourceType: 'User', created: user.createdAt.toISOString(), location: locationOf(base, 'Users', user.id) },
    });
  }

  // Groups.

  private async groups(request: ScimRequest): Promise<ScimAnswer> {
    const { method, id, query } = request;
    const projection = projectionOf(query, SCIM_GROUP_SCHEMA);
    const answer = (status: number, team: DirectoryTeam): ScimAnswer => {
      const body = this.groupResource(team, request.base, projection);
      return { status, body, ...(status === 201 ? { headers: { location: locationOf(request.base, 'Groups', team.id) } } : {}) };
    };
    if (id === undefined) {
      if (method === 'GET') {
        const page = pageOf(query);
        const { total, items } = await this.directory.listTeams(page, this.groupFilter(query), projection.has('members'));
        return listAnswer(
          items.map(team => this.groupResource(team, request.base, projection)),
          total,
          page.offset
        );
      }
      if (method !== 'POST') return scimError(405, `Groups takes no ${method}`);
      const changes = this.groupAttributes(bodyOf(request));
      if (!changes.displayName) throw required('displayName');
      const team = await this.directory.createTeam({ name: changes.displayName, externalId: changes.externalId ?? null, members: changes.members?.replace ?? [] });
      return answer(201, team);
    }
    if (method === 'GET') return answer(200, await this.directory.getTeam(id));
    if (method === 'DELETE') {
      await this.directory.deleteTeam(id);
      return { status: 204, body: null };
    }
    if (method === 'PUT') {
      const changes = this.groupAttributes(bodyOf(request));
      if (!changes.displayName) throw required('displayName');
      const team = await this.directory.updateTeam(id, {
        name: changes.displayName,
        ...(changes.externalId === undefined ? {} : { externalId: changes.externalId }),
        members: { replace: changes.members?.replace ?? [] },
      });
      return answer(200, team);
    }
    if (method !== 'PATCH') return scimError(405, `a Group takes no ${method}`);
    const changes: GroupAttributes = {};
    for (const { op, path, value } of operationsOf(bodyOf(request), SCIM_GROUP_SCHEMA)) {
      if (!path) {
        eachAttribute(value as Json, SCIM_GROUP_SCHEMA, (attribute, inner) => setGroupAttribute(changes, attribute, inner, op === 'add' ? 'add' : 'replace'));
      } else if (path.core && path.name === 'members' && (path.filter !== undefined || path.sub !== undefined)) {
        // members[value eq "id"], which a remove alone can mean.
        const member = path.filter === undefined || path.sub !== undefined ? undefined : parseEquals(path.filter, SCIM_GROUP_SCHEMA);
        if (!member || member.attribute !== 'value') throw new ScimError(400, 'a member is named as members[value eq "<id>"]', path.sub === undefined ? 'invalidFilter' : 'invalidPath');
        if (op !== 'remove') throw new ScimError(400, 'a member is added by the path members, and one named by its value is only removed', 'invalidPath');
        changeMembers(changes, 'remove', [member.value]);
      } else if (op !== 'remove') setGroupAttribute(changes, path, value, op);
      else if (path.core && path.name === 'members') {
        // Some issuers name the members a remove takes in its value.
        if (unassigned(value)) changeMembers(changes, 'replace', []);
        else changeMembers(changes, 'remove', membersOf(value));
      } else setGroupAttribute(changes, path, null, 'replace');
    }
    if (changes.displayName === null) throw new ScimError(400, 'displayName may not be removed', 'mutability');
    const team = await this.directory.updateTeam(id, {
      ...(changes.displayName ? { name: changes.displayName } : {}),
      ...(changes.externalId === undefined ? {} : { externalId: changes.externalId }),
      ...(changes.members ? { members: changes.members satisfies DirectoryMembersChange } : {}),
    });
    // A group may hold thousands, which no issuer reads back from a PATCH
    // unless it asks for the attributes it wants (RFC 7644, section 3.5.2).
    return projection.named ? answer(200, team) : { status: 204, body: null };
  }

  private groupAttributes(body: Json): GroupAttributes {
    const changes: GroupAttributes = {};
    eachAttribute(body, SCIM_GROUP_SCHEMA, (path, value) => setGroupAttribute(changes, path, value, 'replace'));
    return changes;
  }

  private groupFilter(query: URLSearchParams): DirectoryTeamFilter | undefined {
    const text = queryValue(query, 'filter');
    if (text === undefined || text === '') return undefined;
    const filter = parseEquals(text, SCIM_GROUP_SCHEMA);
    const by = { externalid: 'externalId', displayname: 'name', id: 'id' } as const;
    if (!filter || !Object.hasOwn(by, filter.attribute)) {
      throw new ScimError(400, 'a filter of Groups is displayName, externalId or id, eq, and a string', 'invalidFilter');
    }
    return { by: by[filter.attribute as keyof typeof by], value: filter.value };
  }

  private groupResource(team: DirectoryTeam, base: string, projection: Projection): Json {
    return project(projection, {
      schemas: [SCIM_GROUP_SCHEMA],
      id: team.id,
      ...(team.externalId === null ? {} : { externalId: team.externalId }),
      displayName: team.name,
      members: team.members.map(({ id, kind }) => ({
        value: id,
        $ref: locationOf(base, kind === 'user' ? 'Users' : 'Groups', id),
        type: kind === 'user' ? 'User' : 'Group',
      })),
      meta: { resourceType: 'Group', location: locationOf(base, 'Groups', team.id) },
    });
  }

  // Discovery (RFC 7644, section 4).

  /** A discovery endpoint's document, or its list of them; undefined for a name that is none. */
  private documents(endpoint: string, base: string): Json | Json[] | undefined {
    const types = this.directory.hasTeams ? (['User', 'Group'] as const) : (['User'] as const);
    if (endpoint === 'ServiceProviderConfig') return serviceProviderConfig(base);
    if (endpoint === 'ResourceTypes') return types.map(type => resourceType(type, base));
    if (endpoint === 'Schemas') return types.map(type => schemaDocument(type, base));
    return undefined;
  }
}

function project(projection: Projection, resource: Json): Json {
  return Object.fromEntries(Object.entries(resource).filter(([name]) => projection.has(name)));
}

function locationOf(base: string, endpoint: string, id?: string): string {
  return `${base}${SCIM_PATH}/${endpoint}${id === undefined ? '' : `/${id}`}`;
}

function serviceProviderConfig(base: string): Json {
  return {
    schemas: [CONFIG_SCHEMA],
    patch: { supported: true },
    bulk: { supported: false, maxOperations: 0, maxPayloadSize: 0 },
    filter: { supported: true, maxResults: SCIM_MAX_COUNT },
    changePassword: { supported: false },
    sort: { supported: false },
    etag: { supported: false },
    authenticationSchemes: [{ type: 'oauthbearertoken', name: 'Bearer secret', description: "The secret of the server's configuration, in the Authorization header", primary: true }],
    meta: { resourceType: 'ServiceProviderConfig', location: locationOf(base, 'ServiceProviderConfig') },
  };
}

function resourceType(type: 'User' | 'Group', base: string): Json {
  return {
    schemas: [RESOURCE_TYPE_SCHEMA],
    id: type,
    name: type,
    endpoint: `/${type}s`,
    description: type === 'User' ? 'A person the issuer signs in' : "A team of the issuer's directory",
    schema: type === 'User' ? SCIM_USER_SCHEMA : SCIM_GROUP_SCHEMA,
    meta: { resourceType: 'ResourceType', location: locationOf(base, 'ResourceTypes', type) },
  };
}

/** One attribute of a schema document (RFC 7643, section 7). */
function schemaAttribute(name: string, description: string, options: Json = {}): Json {
  return {
    name,
    type: 'string',
    multiValued: false,
    description,
    required: false,
    caseExact: false,
    mutability: 'readWrite',
    returned: 'default',
    uniqueness: 'none',
    ...options,
  };
}

function schemaDocument(type: 'User' | 'Group', base: string): Json {
  const id = type === 'User' ? SCIM_USER_SCHEMA : SCIM_GROUP_SCHEMA;
  const attributes =
    type === 'User'
      ? [
          schemaAttribute('userName', 'The login', { required: true, uniqueness: 'server' }),
          schemaAttribute('externalId', "The subject the issuer's tokens name the user by", { required: true, caseExact: true, uniqueness: 'server' }),
          schemaAttribute('displayName', 'What the user is called'),
          schemaAttribute('name', 'The name displayName is taken from when it is left out', {
            type: 'complex',
            returned: 'never',
            mutability: 'writeOnly',
            subAttributes: [
              schemaAttribute('formatted', 'The full name', { returned: 'never', mutability: 'writeOnly' }),
              schemaAttribute('givenName', 'The given name', { returned: 'never', mutability: 'writeOnly' }),
              schemaAttribute('familyName', 'The family name', { returned: 'never', mutability: 'writeOnly' }),
            ],
          }),
          schemaAttribute('active', 'Whether the user may sign in', { type: 'boolean' }),
        ]
      : [
          schemaAttribute('displayName', "The team's name", { required: true }),
          schemaAttribute('externalId', "The group's id at the issuer", { caseExact: true, uniqueness: 'server' }),
          schemaAttribute('members', 'The users and groups in it', {
            type: 'complex',
            multiValued: true,
            subAttributes: [
              schemaAttribute('value', "The member's id", { required: true, caseExact: true, mutability: 'immutable' }),
              schemaAttribute('$ref', "The member's location", { type: 'reference', referenceTypes: ['User', 'Group'], caseExact: true, mutability: 'readOnly' }),
              schemaAttribute('type', 'What the member is', { canonicalValues: ['User', 'Group'], mutability: 'readOnly' }),
            ],
          }),
        ];
  return {
    schemas: [SCHEMA_SCHEMA],
    id,
    name: type,
    description: type === 'User' ? 'A person the issuer signs in' : "A team of the issuer's directory",
    attributes,
    meta: { resourceType: 'Schema', location: locationOf(base, 'Schemas', id) },
  };
}
