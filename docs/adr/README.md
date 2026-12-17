# Architecture decision records

Significant architectural decisions for CloudDeck, numbered sequentially. An accepted ADR is not rewritten: a later ADR supersedes it and both link to each other.

| ADR | Title | Status |
| --- | --- | --- |
| [0001](0001-backup-operation-reconciliation.md) | Reconcile abandoned backup operations by elapsed time, and stage retention deletions | Accepted |
| [0002](0002-mysql-staged-restore.md) | Restore MySQL through a staging database and one atomic table swap | Accepted |

## Format

Each record states its context, decision, alternatives considered, consequences, risks and references. Status is one of Proposed, Accepted, Superseded by NNNN, or Deprecated.
