# cli-surface Specification

## Purpose

Defines consistent labeling, entitlement visibility, topology display, and accurate help text across core `jnh` commands (`whoami`, `locations`, and `team`).

## Requirements

### Requirement: Whoami formats Ripple provider and shows gateway stop deadline
`jnh whoami` SHALL render `PROVIDER_RIPPLE` as `"ripple"` instead of the raw enum name, and SHALL include an `omitEmpty` `GATEWAY STOPS` (`gatewayStopsAt`) column displaying `entitlement.gateway_stops_at` when set.

#### Scenario: Ripple session renders friendly provider label
- **WHEN** a user signed in with Ripple runs `jnh whoami`
- **THEN** the `PROVIDER` field displays `ripple`

#### Scenario: Gateway stop deadline is shown when set
- **WHEN** `WhoAmIResponse.entitlement.gateway_stops_at` is set
- **THEN** `jnh whoami` displays the formatted timestamp under `GATEWAY STOPS` and omits the column when unset

### Requirement: Locations listing displays geography
`jnh locations` (and `jnh agents regions`, which shares the same view) SHALL include a `GEOGRAPHY` (`geography`) column rendering `GEOGRAPHY_SINGLE_REGION` as `single-region`, `GEOGRAPHY_MULTI_REGION` as `multi-region`, `GEOGRAPHY_GLOBAL` as `global`, `GEOGRAPHY_UNSPECIFIED` as `-`, and any unrecognized value as its raw enum name.

#### Scenario: Locations table includes geography column
- **WHEN** a caller runs `jnh locations`
- **THEN** each row displays its geography label (`single-region`, `multi-region`, `global`, or `-`) alongside location, description, serves, and embedding dims

### Requirement: Team command help reflects CLI custom-role management
The help text for `jnh team` and `jnh team set-role` SHALL accurately state that custom roles can be defined and edited from the CLI via `jnh team roles create|update|delete` rather than claiming roles are defined only in the console.

#### Scenario: Team help describes CLI role management
- **WHEN** a caller runs `jnh team --help` or `jnh team set-role --help`
- **THEN** the output references `jnh team roles create|update|delete` and does not state that roles can only be defined in the console
