## ADDED Requirements

### Requirement: Console manages enterprise model prices
The console's agent gateway page SHALL list the enterprise's model prices in USD per 1M tokens, and let admins add, edit, and delete them and see their change history. It SHALL show which price a typed model name gets and where that price comes from. Members without permission SHALL see prices without controls to change them.

#### Scenario: Add a price for an unpriced model
- **WHEN** usage shows a model as `unpriced` and an admin chooses to add its price
- **THEN** the form opens with that model name filled in

#### Scenario: Member views prices
- **WHEN** a member who cannot manage budgets opens the page
- **THEN** the prices are visible and no add, edit, or delete control is shown
