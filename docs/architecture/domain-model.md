# AccordRail — Domain Model

**Status:** Initial domain design  
**Scope:** Core commercial transaction lifecycle  
**Primary concern:** Data ownership, relationships, invariants and business behaviour.

---

## 1. Domain Overview

AccordRail models the lifecycle of a commercial relationship from agreement to execution and settlement.

The core domain is organized around the following concepts:

```text
Organization
    │
    ├── Counterparty Relationship
    │
    └── Agreement
          │
          ├── Agreement Versions
          │
          └── Commercial Transaction
                    │
                    ├── Obligations
                    │      └── Milestones
                    │
                    ├── Operational Events
                    │
                    ├── Evidence
                    │
                    ├── Invoices
                    │
                    └── Reconciliation
                           │
                           └── Discrepancies
                                  │
                                  └── Disputes
                                         │
                                         └── Settlement Instructions
```

This represents conceptual relationships, not a final database schema.

## 2. Domain Design Principles

The domain model must preserve the following properties:

1. Every commercial transaction has identifiable participating organizations.
2. Every transaction references the applicable agreement and agreement version.
3. Agreement amendments must not silently rewrite historical transaction terms.
4. Obligations must be traceable to their originating agreement terms.
5. Execution records must distinguish expected outcomes from actual outcomes.
6. Evidence must have provenance and an explicit relationship to the relevant business record.
7. Reconciliation must produce explainable results.
8. Discrepancies must be preserved until explicitly resolved.
9. Settlement must be based on approved commercial outcomes.
10. Important domain changes must be attributable and auditable.

## 3. Organization Domain

### 3.1 Organization

Represents a business participating in AccordRail.

Suggested attributes:

| Attribute | Description |
|---|---|
| ID | Unique organization identifier |
| Legal name | Registered business name |
| Display name | User-facing name |
| Status | Active, suspended or archived |
| Created at | Creation timestamp |
| Updated at | Last update timestamp |

An organization is the primary tenant boundary.

Organization-owned data must not become accessible to another organization merely because both organizations participate in the same platform.

### 3.2 User

Represents an individual platform identity.

Suggested attributes:

- User ID.
- Email.
- Display name.
- Authentication identity reference.
- Account status.
- Creation timestamp.

User identity and organization membership are separate concepts.

### 3.3 Membership

Connects a user to an organization.

Suggested attributes:

- Membership ID.
- User ID.
- Organization ID.
- Role.
- Membership status.
- Created at.

A user may belong to multiple organizations.

Permissions must be evaluated within the active organization context.

### 3.4 Counterparty Relationship

Represents a commercial relationship between two organizations.

Suggested attributes:

- Relationship ID.
- Organization A.
- Organization B.
- Relationship status.
- Relationship metadata.
- Creation timestamp.

The relationship should not automatically grant access to every resource owned by either organization.

Access to an individual agreement or transaction must be explicitly established.

## 4. Agreement Domain

### 4.1 Agreement

Represents the logical commercial agreement between participating organizations.

Suggested attributes:

| Attribute | Description |
|---|---|
| ID | Agreement identifier |
| Reference | Human-readable agreement reference |
| Owner organization | Organization responsible for creating the agreement |
| Status | Draft, proposed, active, expired, terminated |
| Current version | Current version reference |
| Effective date | Agreement start |
| Expiration date | Optional end date |
| Created at | Creation timestamp |

An agreement is a long-lived commercial record.

Its versions contain the terms applicable at different points in its lifecycle.

### 4.2 Agreement Version

Represents a specific, immutable revision of an agreement's commercial terms.

Suggested attributes:

- Version ID.
- Agreement ID.
- Version number.
- Structured terms.
- Currency.
- Pricing conditions.
- Quantity conditions.
- Delivery requirements.
- Acceptance criteria.
- Payment conditions.
- Effective date.
- Created by.
- Created at.

Once a version becomes effective and is used by a transaction, its historical meaning must be preserved.

Changes should create a new version or an explicit amendment.

### 4.3 Agreement Terms

Terms should be represented as structured domain data rather than relying exclusively on unstructured document text.

Initial term categories:

- Parties.
- Products or services.
- Quantities.
- Unit prices.
- Currency.
- Delivery deadlines.
- Acceptance criteria.
- Payment terms.
- Milestone conditions.
- Penalties or adjustments where supported.

Avoid embedding every possible commercial clause into the initial schema.

The model should support extension without making the core transaction engine dependent on arbitrary JSON fields.

### 4.4 Agreement Invariants

The initial agreement domain implementation enforces these invariants:

- A new agreement starts in `DRAFT` with version number `1`.
- An amendment appends the next sequential version number and never mutates an existing version.
- Lifecycle transitions are `DRAFT` to `PROPOSED`, `PROPOSED` to `ACTIVE`, and `ACTIVE` to `EXPIRED` or `TERMINATED`. `EXPIRED` and `TERMINATED` are terminal states.
- A version requires an effective timestamp. Its expiration timestamp is optional and, when present, must not precede the effective timestamp.
- Effective, expiration, and delivery-deadline timestamps are normalized to UTC.
- Each line item carries a trimmed, non-empty stable `lineID` (unique within a `Terms` snapshot) and `unit` of measure so amendments and downstream reconciliation can trace lines reliably.
- Amendments are rejected once an agreement is `EXPIRED` or `TERMINATED`, and an amendment's `effectiveAt` must not precede the previous version's `effectiveAt`.

## 5. Commercial Transaction Domain

### 5.1 Commercial Transaction

Represents an execution instance governed by an agreement.

Suggested attributes:

| Attribute | Description |
|---|---|
| ID | Transaction identifier |
| Reference | Human-readable transaction reference |
| Agreement ID | Source agreement |
| Agreement version ID | Applicable agreement version |
| Buyer organization ID | Buyer |
| Supplier organization ID | Supplier |
| Status | Current transaction state |
| Created at | Creation timestamp |
| Updated at | Last update timestamp |

The transaction is the central operational aggregate.

It connects obligations, execution records, evidence, invoices, reconciliation and settlement.

### 5.2 Transaction State

Initial conceptual states:

```text
CREATED
   │
   ▼
ACTIVE
   │
   ├──────────────► CANCELLED
   │
   ▼
FULFILMENT_IN_PROGRESS
   │
   ▼
FULFILMENT_COMPLETED
   │
   ▼
RECONCILIATION_PENDING
   │
   ├──────────────► DISPUTED
   │                    │
   │                    ▼
   │                RESOLVED
   │
   ▼
APPROVED_FOR_SETTLEMENT
   │
   ▼
SETTLEMENT_PENDING
   │
   ▼
SETTLED
```

This is an initial lifecycle sketch, not a final state machine.

Important distinctions:

- Fulfilment may be partial.
- Reconciliation may be repeated after new information.
- A transaction may have multiple invoices.
- Disputes may concern only part of a transaction.
- Settlement may occur in multiple approved portions.

Do not force every transaction into one linear status sequence.

The transaction state should summarize the overall lifecycle, while individual obligations, invoices, disputes and settlement instructions retain their own states.

## 6. Obligation Domain

### 6.1 Obligation

Represents an expected responsibility derived from an agreement or an approved transaction amendment.

Suggested attributes:

- Obligation ID.
- Transaction ID.
- Source agreement term reference.
- Responsible organization ID.
- Obligation type.
- Description.
- Expected quantity or amount.
- Unit of measurement.
- Due date.
- Status.
- Created at.

Examples:

- Supplier must deliver 10,000 components.
- Buyer must inspect delivered goods.
- Buyer must pay an approved invoice within agreed terms.
- Supplier must provide a quality certificate.

### 6.2 Obligation Status

Initial statuses:

- PENDING.
- IN_PROGRESS.
- PARTIALLY_COMPLETED.
- COMPLETED.
- OVERDUE.
- CANCELLED.
- DISPUTED.

Status transitions must be validated.

An obligation must not be marked complete simply because an external event was received.

### 6.3 Milestone

Represents an operational checkpoint within an obligation.

Suggested attributes:

- Milestone ID.
- Obligation ID.
- Name.
- Expected date.
- Actual completion date.
- Status.
- Completion evidence reference.

Examples:

- Production completed.
- Shipment dispatched.
- Goods received.
- Inspection completed.
- Service delivered.

Milestones provide a structured view of execution progress.

## 7. Operational Event Domain

### 7.1 Operational Event

Represents an observed event affecting a commercial transaction or obligation.

Examples:

- Shipment created.
- Shipment dispatched.
- Goods received.
- Quantity accepted.
- Inspection failed.
- Invoice submitted.
- External payment confirmed.

Suggested attributes:

- Event ID.
- Transaction ID.
- Related obligation ID, if applicable.
- Event type.
- Source organization.
- Source system.
- External event reference.
- Event timestamp.
- Recorded timestamp.
- Event payload reference.
- Processing status.

Distinguish between:

- When the external event actually occurred.
- When AccordRail received it.
- When AccordRail processed it.

### 7.2 Event Processing

External event processing must support:

- Duplicate detection.
- Idempotency.
- Source identification.
- Validation.
- Retry handling.
- Failure tracking.

A received event must not automatically be treated as verified commercial evidence.

## 8. Evidence Domain

### 8.1 Evidence Artifact

Represents a document or record supporting a business claim or action.

Examples:

- Delivery receipt.
- Inspection report.
- Quality certificate.
- Invoice attachment.
- Acceptance confirmation.
- Approval record.

Suggested attributes:

- Evidence ID.
- Transaction ID.
- Related obligation ID.
- Evidence type.
- Storage reference.
- Content hash.
- Submitted by.
- Submitting organization.
- Submitted at.
- Review status.

### 8.2 Evidence Lifecycle

Initial statuses:

- SUBMITTED.
- UNDER_REVIEW.
- ACCEPTED.
- REJECTED.
- SUPERSEDED.

Evidence should retain its submission history.

Replacing a document must not silently destroy the previous evidence record.

### 8.3 Evidence Integrity

Where practical:

- Store cryptographic content hashes.
- Preserve upload metadata.
- Record the submitting identity.
- Record the associated organization.
- Keep access controlled.
- Maintain review decisions.

A content hash helps detect changes to a file but does not independently prove the truth of its contents.

## 9. Invoice Domain

### 9.1 Invoice

Represents a financial claim submitted by one organization to another.

Suggested attributes:

- Invoice ID.
- Transaction ID.
- Issuing organization.
- Receiving organization.
- External invoice reference.
- Currency.
- Subtotal.
- Tax amount.
- Total amount.
- Invoice date.
- Due date.
- Status.
- Evidence reference.

A transaction may contain multiple invoices.

### 9.2 Invoice Status

Initial statuses:

- SUBMITTED.
- UNDER_REVIEW.
- RECONCILED.
- PARTIALLY_RECONCILED.
- DISPUTED.
- APPROVED.
- REJECTED.
- CANCELLED.

Invoice approval and settlement completion are separate business events.

An approved invoice does not necessarily mean payment has occurred.

## 10. Reconciliation Domain

### 10.1 Reconciliation Run

Represents an execution of reconciliation rules against a defined set of transaction records.

Suggested attributes:

- Reconciliation ID.
- Transaction ID.
- Invoice ID, where applicable.
- Rule-set version.
- Execution timestamp.
- Input references.
- Result.
- Initiating actor or process.

A reconciliation run should be reproducible from its recorded inputs and rule-set version.

### 10.2 Reconciliation Dimensions

Initial dimensions:

**Quantity reconciliation**

- Contracted quantity.
- Dispatched quantity.
- Delivered quantity.
- Accepted quantity.
- Invoiced quantity.

**Price reconciliation**

- Contractual unit price.
- Invoiced unit price.
- Approved adjustments.

**Amount reconciliation**

- Expected amount.
- Invoiced amount.
- Taxes.
- Discounts.
- Adjustments.
- Currency.

Reconciliation must use exact monetary representations and explicit currency semantics.

### 10.3 Discrepancy

Represents a mismatch detected during reconciliation.

Suggested attributes:

- Discrepancy ID.
- Transaction ID.
- Reconciliation run ID.
- Discrepancy category.
- Expected value.
- Actual value.
- Difference.
- Currency or unit where applicable.
- Severity.
- Status.
- Resolution reference.

Examples:

- Delivered quantity below contracted quantity.
- Accepted quantity below delivered quantity.
- Invoice quantity exceeds accepted quantity.
- Invoice price differs from agreement terms.

Discrepancies must be explicit records, not just warning messages.

### 10.4 Rule set v1

`internal/reconciliation` implements the first rule set as a pure function.

- Quantities are whole units; money is an integer number of minor units with a currency code.
- Rules run in a fixed order: currency, delivery, acceptance, invoiced quantity, unit price, invoice subtotal, invoice amount against the accepted quantity at the agreed price, invoice total.
- `matched` means no differences. `partially_reconciled` means the only differences are delivery or acceptance shortfalls. Every other case is `discrepancy_detected`.
- When the invoice currency differs from the agreement currency, prices and amounts are not compared across them.
- Tax is checked only as subtotal plus tax equals total; no tax rate rule exists yet. Discounts, adjustments and dispatched quantity are not yet covered.
- A run never approves a settlement.

### 10.5 Rule-set versions and replay

Each released rule set is a `RuleSet` registered under a fixed version, `v` followed by a number. A run names one version and only that rule set is applied. An unregistered version is an error; there is no fallback to another or a newer version.

`Replay` takes the `input` object of an encoded run and evaluates it under the version recorded there. The input and the run are encoded with `encoding/json` from structs, so field order is fixed, and the evaluation timestamp is stored in UTC. A replay request with an unknown field is rejected.

Before any rule set is applied, the registry rejects text that is not valid UTF-8 and evaluation times outside the years 0 to 9999: a run stored as JSON could not keep them exactly. No recorded run can contain either, so this does not affect replay.

To introduce a new version:

1. Add a type implementing `RuleSet` in its own file, and register it next to the earlier versions. Keep the earlier versions registered.
2. Do not change the results of a released version, including through helpers or validation it shares with the new one. Copy what has to differ.
3. A new input, run or discrepancy field must be tagged `omitempty` and left empty by earlier versions, so that their encoded form does not change.
4. Add golden runs for the new version under `internal/reconciliation/testdata/`, and leave the existing golden files as they are.

A fix that changes any result of a released version is also a new version.

## 11. Dispute Domain

### 11.1 Dispute

Represents a formal resolution process for a discrepancy or contested commercial outcome.

Suggested attributes:

- Dispute ID.
- Transaction ID.
- Related discrepancy IDs.
- Initiating organization.
- Assigned organization.
- Category.
- Description.
- Status.
- Resolution.
- Created at.
- Resolved at.

### 11.2 Dispute Lifecycle

Initial statuses:

- OPEN.
- UNDER_REVIEW.
- WAITING_FOR_EVIDENCE.
- RESOLUTION_PROPOSED.
- RESOLVED.
- REJECTED.
- ESCALATED.
- CLOSED.

A dispute may involve multiple evidence records and multiple related discrepancies.

Resolution must preserve the original discrepancy and record the decision separately.

## 12. Settlement Domain

### 12.1 Settlement Instruction

Represents an approved instruction to hand off a financial outcome to an external financial or accounting system.

Suggested attributes:

- Settlement ID.
- Transaction ID.
- Related invoice IDs.
- Approved amount.
- Currency.
- Payer organization.
- Payee organization.
- Approval status.
- External reference.
- Handoff status.
- Created at.
- Approved at.

### 12.2 Settlement Lifecycle

Initial statuses:

- DRAFT.
- PENDING_APPROVAL.
- APPROVED.
- READY_FOR_HANDOFF.
- HANDED_OFF.
- CONFIRMED.
- FAILED.
- CANCELLED.

Settlement instructions must be idempotent.

A retry must not accidentally create duplicate external payment instructions.

The platform must distinguish an approved settlement instruction from confirmed external payment.

## 13. Audit Domain

### 13.1 Audit Event

Represents a historical record of an important business action.

Suggested attributes:

- Audit event ID.
- Organization context.
- Actor ID.
- Action type.
- Resource type.
- Resource ID.
- Previous state reference.
- New state reference.
- Timestamp.
- Correlation ID.
- Additional metadata.

Examples:

- Agreement version created.
- Agreement approved.
- Transaction activated.
- Evidence accepted.
- Reconciliation completed.
- Dispute resolved.
- Settlement approved.

Audit records should be append-only from the application's perspective.

Sensitive data must not be copied unnecessarily into audit metadata.

## 14. Entity Relationships

The following relationships guide the initial relational design:

| Relationship | Cardinality |
|---|---|
| Organization → Membership | One-to-many |
| User → Membership | One-to-many |
| Organization → Agreement | One-to-many |
| Agreement → Agreement Version | One-to-many |
| Agreement → Transaction | One-to-many |
| Agreement Version → Transaction | One-to-many |
| Transaction → Obligation | One-to-many |
| Obligation → Milestone | One-to-many |
| Transaction → Operational Event | One-to-many |
| Transaction → Evidence | One-to-many |
| Transaction → Invoice | One-to-many |
| Transaction → Reconciliation Run | One-to-many |
| Reconciliation Run → Discrepancy | One-to-many |
| Transaction → Dispute | One-to-many |
| Transaction → Settlement Instruction | One-to-many |

Some relationships may be many-to-many in later iterations.

For example, evidence can support multiple obligations, and a dispute can cover several discrepancies.

Use explicit association records where the relationship itself requires metadata, permissions, or history.

## 15. Aggregate Boundaries

An aggregate defines a consistency boundary for domain operations.

Initial candidates:

### Organization Aggregate

Owns organization profile and organization-level state.

Membership may be managed through a dedicated identity or organization application service.

### Agreement Aggregate

Owns agreement lifecycle and version creation.

Agreement version changes must be controlled through agreement operations.

### Transaction Aggregate

Owns transaction identity and lifecycle.

It references agreement versions and coordinates related business processes without necessarily owning every associated record.

### Obligation Aggregate

Owns obligation state and milestone progression.

### Invoice Aggregate

Owns invoice submission and approval lifecycle.

### Reconciliation Aggregate

Owns reconciliation execution and its results.

### Dispute Aggregate

Owns dispute resolution state.

### Settlement Aggregate

Owns settlement instruction lifecycle and approval state.

Aggregate boundaries should be validated during implementation.

Avoid placing the entire commercial transaction into one enormous aggregate with every related record loaded and updated together.

## 16. Core Business Invariants

The following invariants must be enforced.

### Agreement

- An agreement must have identifiable participating organizations.
- Agreement versions must have unique version numbers within an agreement.
- Historical versions must not be silently overwritten.
- A transaction must reference a valid agreement version.

### Transaction

- A transaction must have valid participating organizations.
- Its applicable agreement version must be preserved.
- Invalid state transitions must be rejected.
- Cancelled transactions must not accept ordinary execution updates.

### Obligations

- An obligation must have a responsible organization.
- Completion must satisfy the obligation's completion rules.
- Partial completion must be represented explicitly.

### Evidence

- Evidence must have an identifiable submitter.
- Evidence must be associated with an authorized organization.
- Rejected or superseded evidence must remain traceable.

### Reconciliation

- Reconciliation must use identifiable inputs.
- Monetary values must use exact arithmetic.
- Results must identify the rule-set version.
- Reconciliation must not silently approve financial outcomes.

### Disputes

- A dispute must reference a relevant commercial issue.
- Resolution must preserve the original discrepancy.
- Resolution decisions must be attributable.

### Settlement

- Settlement requires the applicable approval.
- Settlement must reference its approved financial basis.
- External handoff must be retry-safe.
- Handoff and payment confirmation must remain distinct.

## 17. Temporal and Versioning Considerations

Commercial data changes over time.

The model must distinguish:

- Effective time: when a commercial fact applies.
- Recorded time: when AccordRail records the fact.
- Event time: when an external event occurred.
- Processing time: when AccordRail processed that event.

These distinctions are particularly important for:

- Agreement amendments.
- Late-arriving delivery events.
- Invoice corrections.
- Reconciliation reruns.
- Dispute decisions.
- Settlement confirmations.

Do not introduce a universal temporal database abstraction without a concrete requirement.

Use explicit timestamps and version references for the initial implementation.

## 18. Money and Quantity Representation

Money must never use binary floating-point arithmetic.

Use one consistent monetary representation across the domain.

The initial design should evaluate:

- PostgreSQL `NUMERIC` for exact decimal amounts.
- Go decimal arithmetic or carefully defined integer minor-unit calculations.
- Explicit ISO currency codes.
- Currency-specific precision rules.
- Rounding policy and rounding stage.

Quantities should include explicit units of measurement.

A quantity of 100 components must not be treated as interchangeable with 100 kilograms or 100 hours.

## 19. Data Ownership and Change History

Every domain module owns its business rules and state transitions.

Other modules must not directly modify its internal records.

Changes to important commercial facts should be represented through explicit operations.

Examples:

- Agreement amendment.
- Invoice correction.
- Evidence replacement.
- Dispute resolution.
- Settlement cancellation.

Historical records should remain meaningful after these operations.

## 20. Initial Schema Design Guidance

The initial database schema should prioritize the first complete workflow.

Recommended implementation order:

1. Organizations and memberships.
2. Counterparty relationships.
3. Agreements and agreement versions.
4. Commercial transactions.
5. Obligations and milestones.
6. Operational events.
7. Evidence metadata.
8. Invoices.
9. Reconciliation runs and discrepancies.
10. Disputes.
11. Settlement instructions.
12. Audit and outbox records.

Do not create every possible table before understanding the required operations.

For each table, define:

- Primary key.
- Organization ownership.
- Foreign keys.
- Uniqueness constraints.
- Indexes.
- Lifecycle status.
- Creation and update timestamps.
- Concurrency strategy where needed.

The schema must be driven by explicit domain operations and access patterns.

---

## 21. Open Domain Decisions

The following decisions require explicit review before they become permanent implementation assumptions:

1. Whether an agreement can contain more than two direct counterparties.
2. How agreement amendments affect already-active transactions.
3. Whether one transaction can contain multiple currencies.
4. How a transaction represents multiple deliveries and partial acceptances.
5. Whether invoices can cover multiple transactions.
6. Whether one discrepancy can produce multiple disputes.
7. How partial settlement and settlement adjustments are represented.
8. Which business records require immutable snapshots.
9. Which domain events are internal and which are externally published.
10. Whether a counterparty relationship requires mutual acceptance.

These decisions should be resolved based on the initial commercial workflow and documented as Architecture Decision Records where appropriate.

## 22. Domain Model Guiding Question

Every domain operation should help answer:

**What commercial obligation exists, who is responsible, what evidence demonstrates execution, how does actual performance compare with agreed terms, and what action is authorized next?**
