## Purpose

Define in-process CEL evaluation for `runtime/cel`: native variable binding, ontology-aware object normalization, SPI error semantics, and built-in helpers for time, actor authorization, links, and JSON Schema validation.

## Requirements

### Requirement: In-process evaluation

`runtime/cel` SHALL expose `Eval(expr string, vars map[string]any) (any, error)` and evaluate the expression with cel-go in the same process. Every variable SHALL be declared dynamic. Evaluation SHALL NOT use gRPC, a sidecar, or protobuf Value as the variable representation.

#### Scenario: Boolean expression over a native map

- **WHEN** `Eval` runs `params.quantity > 0` with `params.quantity` set to the integer 3
- **THEN** the result is the boolean true and the error is nil

#### Scenario: Integer stays an integer

- **WHEN** `Eval` runs `params.quantity == 3` with `params.quantity` set to the integer 3
- **THEN** the result is the boolean true

### Requirement: CEL failures use the spi sentinel

Compile failures and runtime failures SHALL be wrapped so that `errors.Is(err, spi.ErrCelEval)` is true. A successful evaluation whose result is not true SHALL NOT return `spi.ErrCelEval`.

#### Scenario: Illegal expression

- **WHEN** `Eval` runs `this is not valid CEL !!!` with an empty variable map
- **THEN** the error satisfies `errors.Is(err, spi.ErrCelEval)`
- **THEN** the error does not satisfy `errors.Is(err, spi.ErrPreconditionFailed)`

### Requirement: Object normalization keeps links and nulls

Before evaluation, object maps and `spi.OntologyObject` values SHALL drop only keys for which `spi.IsSystemField` is true. When `_id` is present and the map has no `id`, the value SHALL also be available as `id`. Keys that are not system fields, including `_links`, SHALL be preserved. A nil business-field value SHALL be preserved as CEL null.

#### Scenario: System id is aliased and tenant is hidden

- **WHEN** `Eval` runs `book.id == "b-1" && !has(book._tenantId)` and `book` has `_id` `b-1` and `_tenantId` `t-1`
- **THEN** the result is true

#### Scenario: Null field stays null

- **WHEN** `Eval` runs `patient.currentWard != null && patient.currentWard.name == "Ward A"` and `patient.currentWard` is nil
- **THEN** the result is false and the error is nil

### Requirement: Timestamps and durations

A `time.Time` value SHALL enter CEL as a timestamp and SHALL be returned as a `time.Time`. `duration` SHALL parse an ISO 8601 duration of the form `P[nD]T[nH][nM][nS]` into a `time.Duration`. Timestamp plus duration SHALL be valid. A string that is already RFC3339 text SHALL remain a string.

#### Scenario: now plus two hours

- **WHEN** `Eval` runs `now + duration("PT2H")` and `now` is a `time.Time`
- **THEN** the result is a `time.Time` two hours after `now`

#### Scenario: ISO 8601 duration value

- **WHEN** `Eval` runs `duration("PT30M")` with no variables
- **THEN** the result is a `time.Duration` of 30 minutes

### Requirement: Actor role and permission functions

`hasRole(role)` SHALL return true when the receiver's `roles` list contains that string. `hasPermission(permission, resource)` SHALL return true when the receiver's `permissions` list contains a matching `permission` and `resource` pair.

#### Scenario: Role present and absent

- **WHEN** actor.roles is `["procurement_manager", "viewer"]`
- **THEN** `actor.hasRole("procurement_manager")` is true
- **THEN** `actor.hasRole("supply_chain_admin")` is false

#### Scenario: Permission pair

- **WHEN** actor.permissions contains `{permission: "read", resource: "patient"}`
- **THEN** `actor.hasPermission("read", "patient")` is true
- **THEN** `actor.hasPermission("write", "patient")` is false

### Requirement: Link presence functions

`has_link(object, linkType)` SHALL return true when `object._links[linkType]` is present. `count_links(object, linkType)` SHALL return the length of that list, 1 when the value is present and not a list, and 0 when it is absent. Neither function SHALL consult an active flag.

#### Scenario: Link type present and missing

- **WHEN** patient.`_links.AdmittedTo` is a non-empty list and `OccupiesBed` is absent
- **THEN** `has_link(patient, "AdmittedTo")` is true
- **THEN** `has_link(patient, "OccupiesBed")` is false
- **THEN** `count_links(patient, "AdmittedTo")` equals the list length

### Requirement: JSON Schema validation helper

`validateJsonSchema(data, schema)` SHALL validate `data` when `schema` is an inline JSON Schema whose text begins with `{`, and SHALL return true when `schema` is any other string.

#### Scenario: Inline schema rejects a type mismatch

- **WHEN** `validateJsonSchema` is called with data that does not satisfy an inline schema
- **THEN** the result is false

#### Scenario: URI schema is accepted

- **WHEN** `validateJsonSchema` is called with a schema string that does not begin with `{`
- **THEN** the result is true
