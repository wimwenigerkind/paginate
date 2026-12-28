# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.3.0] - 2026-12-28

### Added

- `PlanKeyset[T]`, keyset pagination for a query the caller runs itself, on
  any database. Its cursors and `Meta` are byte-identical to those of `Keyset`
  for the same rows, so cursors from either path work in the other.

### Fixed

- `Keyset` failed from the second page on when the first sort column held a
  slice or an array without `driver.Valuer`, such as the standard library's
  `uuid.UUID`: GORM bound it as one placeholder per element.

## [0.2.0] - 2026-10-27

### Changed

- The minimum Go version is now 1.26, up from 1.25.
- Updated all dependencies, including gin 1.12.0.

## [0.1.0] - 2026-10-27

### Added

- Keyset (cursor) pagination via `Keyset[T]`, with forward and backward paging.
- Offset pagination via `Offset[T]` for page-number interfaces.
- `Allowlist`, declaring in Go which sort orders a client may request.
- `Validate[T]`, a boot-time check of the allowlist against the live schema.
- Typed errors carrying a stable `Code`, matchable with `errors.Is`.
- `ginx`: query-string binding and a single 400 response shape.
- Integration tests against real PostgreSQL, including concurrent writes during
  paging and a query-plan assertion.

[Unreleased]: https://github.com/wimwenigerkind/paginate/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/wimwenigerkind/paginate/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/wimwenigerkind/paginate/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/wimwenigerkind/paginate/releases/tag/v0.1.0
