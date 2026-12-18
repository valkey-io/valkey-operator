# Maintainers

## Overview

The Valkey Operator is a sub-project of [Valkey](https://github.com/valkey-io/valkey).
The core [GOVERNANCE.md](https://github.com/valkey-io/valkey/blob/unstable/GOVERNANCE.md) applies to every repository in the valkey-io organization.
The Valkey Technical Steering Committee (TSC) delegates day-to-day decisions for this project to the maintainers listed below, and keeps the ability to overrule them.

This document lists the maintainers and committers of this repository and what is expected of each role.

## Roles

- **Committers** have write access to this repository. They review and merge pull requests.
- **Maintainers** have full access to this repository and own its governance. They are also committers.

## Current Maintainers

Maintainers listed in alphabetical order by their GitHub ID.

| Maintainer     | GitHub ID   | Affiliation |
| -------------- | ----------- | ----------- |
| Björn Svensson | @bjosv      | Ericsson    |
| Dan Molik      | @dmolik     | Hyperspike  |
| Joe Heyburn    | @jdheyburn  | Braze       |

## Current Committers

Committers listed in alphabetical order by their GitHub ID.

| Committer        | GitHub ID        | Affiliation |
| ---------------- | ---------------- | ----------- |
| Ishan Jain       | @Bloodraven21    | Mastercard  |
| Deepak Punjabi   | @deepakpunjabi   | Flipkart    |
| Sagar Utekar     | @Sagar2366       | CrowdStrike |
| Sandeep Kunusoth | @sandeepkunusoth |             |

## Expectations

### Committers

- Review pull requests in the areas you know, following [CONTRIBUTING.md](CONTRIBUTING.md).
- Merge a pull request only when it has an approving review from someone other than the author and CI passes.
- Triage new issues and discussions: label them, ask for missing details, and close duplicates.
- Keep your affiliation in this file current.

### Maintainers

Everything expected of a committer, plus:

- Set the project roadmap and decide on changes to the API, such as new or removed CRD fields.
- Cut releases and publish release notes.
- Respond to security reports, following the Valkey [security policy](https://github.com/valkey-io/valkey/blob/unstable/SECURITY.md).
- Nominate and vote on new committers and maintainers.
- Raise changes to this document as pull requests.

## Decision Making

Maintainers make decisions by consensus.
When consensus cannot be reached, the maintainers decide by a simple majority vote, and a tie keeps the status quo.
Changes that affect backward compatibility or the public API should be raised as an issue or [design discussion](https://github.com/valkey-io/valkey-operator/discussions/categories/design) before substantial implementation work begins.

## Organization Diversity

Valkey core limits any one organization to one third of the TSC.
This project aims for the same limit across its maintainers.

## Becoming a Committer or Maintainer

Contributors who make significant and sustained contributions, through code, reviews, or issue triage, will be considered for committer.
Committers who show sustained judgement on reviews and project direction will be considered for maintainer.

Any maintainer can nominate a candidate.
The maintainers decide by consensus, falling back to a simple majority vote.
Discussion of nominations is private; the outcome is recorded by a pull request to this file.

## Stepping Down and Inactivity

A committer or maintainer can step down at any time by opening a pull request that moves them to the former members table.

If a committer or maintainer is unresponsive for more than six months, the remaining maintainers may remove them by a simple majority vote.
Former members can return through the nomination process above.

## Former Maintainers and Committers

| Name | GitHub ID | Role | Term | Affiliation |
| ---- | --------- | ---- | ---- | ----------- |

## License of this document

This document is adapted from the Valkey [GOVERNANCE.md](https://github.com/valkey-io/valkey/blob/unstable/GOVERNANCE.md) and may be used, modified, and/or distributed under the terms of the
[Creative Commons Attribution 4.0 International (CC-BY) license](https://creativecommons.org/licenses/by/4.0/legalcode).
