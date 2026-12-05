# Governance

burrowDB is an open-source project under the [Apache License 2.0](LICENSE), started and maintained by
TestZeus. This document says who decides what, and how to become one of them. It is deliberately small
and will grow with the project.

## Roles

**Users** run burrowDB and tell us what works and what does not, through issues and discussions.

**Contributors** send pull requests, review them, improve docs, answer questions and triage issues.
Anyone can be a contributor; no permission is needed.

**Maintainers** are listed in [MAINTAINERS.md](MAINTAINERS.md). They:

- review and merge pull requests, and own an area of the code where they choose to;
- triage issues and keep the [roadmap](ROADMAP.md) current;
- keep the engine fork in step with upstream PocketBase ([engine/PATCHES.md](engine/PATCHES.md));
- cut releases and handle security reports ([SECURITY.md](SECURITY.md));
- uphold the [Code of Conduct](CODE_OF_CONDUCT.md).

## Decisions

- Most decisions happen in pull requests and issues, by **lazy consensus**: a proposal goes ahead when
  no maintainer objects within a reasonable time (normally three working days for anything beyond a
  small fix).
- A pull request needs the approval of one maintainer who did not write it. Changes to the engine
  patch series, the cluster model (roles, cron leases, the realtime bridge, the migrate step), the
  security model or the release process need two once MAINTAINERS.md lists at least three
  maintainers; until then one approval plus green CI is enough, and the reviewer notes the extra care
  in the review.
- Larger changes (new components, storage or protocol changes, breaking changes) start as an issue
  that describes the problem and the approach, and update [docs/DESIGN.md](docs/DESIGN.md) when
  accepted.
- If consensus cannot be reached, maintainers vote; a simple majority of maintainers decides.

## Upstream

burrowDB follows PocketBase; it does not compete with it. Fixes that also apply to PocketBase or to
fondoger/pocketbase are offered upstream when their maintainers want them. Where burrowDB and
upstream disagree about PocketBase behaviour, upstream's behaviour is the default.

## Becoming a maintainer

Contributors who have made sustained, high-quality contributions (code, reviews, docs, triage) over
several months can be nominated by any maintainer. The nomination is accepted when a majority of
maintainers agree and nobody objects with a concrete reason within a week. New maintainers are added
to MAINTAINERS.md.

Maintainers who are inactive for six months, or who ask to step down, move to the emeritus list. They
can return by asking.

## Changes to this document

Changes to governance are made by pull request and need the approval of a majority of maintainers.
