# Spec Delta

## Purpose

Defines the terminal surface for reporting memory formation units, warnings, and commit supersession counts through `jnh agents memory` and `jnh scopes memory`.

## ADDED Requirements

### Requirement: Formation receipts display units, summarized structures, and redactions
In table mode, `jnh agents memory form` (and finished formation receipts from `jnh agents memory formation`) SHALL display `formation_units` when greater than zero, print warnings for each entry in `summarized_structures` (naming turn index, description, summarized count, and pointing to `memory commit`), and print a notice for each entry in `redactions` (naming turn index and masked count). Structured formats SHALL preserve the full response verbatim.

#### Scenario: Receipt reports formation units and summarized structures
- **WHEN** a formation response reports `formation_units: 3` and a `summarized_structures` entry on turn 2 describing `"1 table"` with `summarized_count: 1`
- **THEN** table output prints the formation unit count and a warning noting turn 2 summarized 1 table and recommending `memory commit` for verbatim retention

#### Scenario: Receipt reports egress redactions
- **WHEN** a formation response includes a `redactions` entry for turn 0 with `masked_count: 2`
- **THEN** table output prints a notice reporting 2 masked replacement(s) on turn 0

### Requirement: Memory commit receipts display supersession counts when present
In table mode, `jnh agents|scopes memory commit` SHALL print `edge supersessions` and `chunk supersessions` rows in the receipt table when either `edge_supersessions` or `chunk_supersessions` is greater than zero. When both are zero, the receipt table SHALL omit those rows to match existing output.

#### Scenario: Commit with supersessions prints counts
- **WHEN** a commit response reports `edge_supersessions: 2` and `chunk_supersessions: 1`
- **THEN** the receipt table includes `edge supersessions` with `2` and `chunk supersessions` with `1`

#### Scenario: Commit without supersessions keeps output unchanged
- **WHEN** a commit response reports `edge_supersessions: 0` and `chunk_supersessions: 0`
- **THEN** the receipt table omits supersession rows
