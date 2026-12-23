import { Contact, Identity, Temporal } from "superscalar";
import { Nullable, Validate, display } from "@superschematic/schema";
import {
  Authenticated,
  FilterBy,
  HttpMethod,
  SearchQuery,
  SortBy,
  mcp,
  paginated,
  requirePermission,
  rest,
  source,
  tableOperation
} from "@superschematic/api";
import { Customer } from "@desk/desk-db";

// titleField is what a generated form lists a customer by, where a field
// holds a customer's id.
@display({ noun: "Customer", plural: "Customers", titleField: "name" })
@source(Customer)
export abstract class CustomerView {
  id: Identity.UUID;
  // The list sorts by it, so the bound is said here too: it bounds a page's cursor.
  name: Validate<string, { minLength: 1; maxLength: 200 }>;
  email: Contact.Email;
  company: Nullable<string>;
  createdAt: Temporal.DateTime;
}

@source(Customer)
export abstract class CreateCustomerInput {
  // The person's name.
  name: Validate<string, { minLength: 1; maxLength: 200 }>;
  // No two customers share one.
  email: Contact.Email;
  // Where they work, if they write for a company.
  company: Nullable<Validate<string, { minLength: 1; maxLength: 200 }>>;
}

@source(Customer)
export abstract class UpdateCustomerInput {
  // The person's name.
  name: Nullable<Validate<string, { minLength: 1; maxLength: 200 }>>;
  // No two customers share one.
  email: Nullable<Contact.Email>;
  // Where they work, or null for no company.
  company: Nullable<Validate<string, { minLength: 1; maxLength: 200 }>>;
}

// Each method is a route the build serves: @tableOperation leaves nothing
// to implement. The comment above one is its OpenAPI and MCP description.
//
// The class's @mcp sets its tools' policy: an agent reads as it likes, and
// a write waits until the person confirms it.
@mcp({ reads: "auto", writes: "ask" })
export class Customers extends Authenticated {
  // The desk's customers, by name, searched by their name.
  @rest(HttpMethod.GET, "customers")
  @requirePermission(["customers.read"])
  @paginated({ defaultLimit: 25, maxLimit: 100, defaultSort: "name" })
  @tableOperation()
  listCustomers(
    q: SearchQuery<Validate<string, { maxLength: 100 }>>,
    sort: SortBy<CustomerView, ["name", "createdAt"]>,
    filter: FilterBy<CustomerView, ["email", "company"]>
  ): CustomerView[] {
    throw new Error("schema declaration only");
  }

  // Adds a customer. Two customers cannot share an email address.
  @rest(HttpMethod.POST, "customers")
  @requirePermission(["customers.write"])
  @tableOperation()
  createCustomer(input: CreateCustomerInput): CustomerView {
    throw new Error("schema declaration only");
  }

  // Changes a customer's name, email address or company.
  @rest(HttpMethod.PATCH, "customers/{id}")
  @requirePermission(["customers.write"])
  @tableOperation()
  updateCustomer(id: Identity.UUID, input: UpdateCustomerInput): CustomerView {
    throw new Error("schema declaration only");
  }

  // Deletes a customer who has no tickets.
  @rest(HttpMethod.DELETE, "customers/{id}")
  @requirePermission(["customers.write"])
  @mcp({ hidden: true, reason: "A person deletes a customer in the site; no agent's task needs it." })
  @tableOperation()
  deleteCustomer(id: Identity.UUID): CustomerView {
    throw new Error("schema declaration only");
  }
}
