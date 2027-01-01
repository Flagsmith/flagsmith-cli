# Changelog

## [2.1.1](https://github.com/Flagsmith/flagsmith-cli/compare/v2.1.0...v2.1.1) (2027-01-01)


### Tests

* Queue a recent event in TestSelfTelemetryInspect ([#144](https://github.com/Flagsmith/flagsmith-cli/issues/144)) ([47c34f5](https://github.com/Flagsmith/flagsmith-cli/commit/47c34f5ef57555119ad96ff30d94e557ffae022e))

## [2.1.0](https://github.com/Flagsmith/flagsmith-cli/compare/v2.0.0...v2.1.0) (2026-12-21)


### Features

* `flagsmith self` ([#133](https://github.com/Flagsmith/flagsmith-cli/issues/133)) ([d671edb](https://github.com/Flagsmith/flagsmith-cli/commit/d671edb3f08a082686d1cbafa9dbda1218d72f03))
* Record a flagsmith.cli.command.executed event per invocation ([#136](https://github.com/Flagsmith/flagsmith-cli/issues/136)) ([7d69fee](https://github.com/Flagsmith/flagsmith-cli/commit/7d69feec031b73196792802febfd6c7cb31a1cbe))
* Send CLI telemetry events through the events API ([#134](https://github.com/Flagsmith/flagsmith-cli/issues/134)) ([ed52c2a](https://github.com/Flagsmith/flagsmith-cli/commit/ed52c2a492521325d53bb1ccc1473e51ef8e2a8c))


### Bug Fixes

* `flagsmith init` fails with `invalid_grant` on an expired session ([#110](https://github.com/Flagsmith/flagsmith-cli/issues/110)) ([1bef28c](https://github.com/Flagsmith/flagsmith-cli/commit/1bef28ccb92d06bd7ddc94eed6fcf2cf6e3ba343))
* **ci:** Homebrew cask ships no shell completions ([#102](https://github.com/Flagsmith/flagsmith-cli/issues/102)) ([2d55665](https://github.com/Flagsmith/flagsmith-cli/commit/2d55665ea33b016708c62fd9ff53559175852c23))
* **ci:** npm publish fails with `Cannot find module 'yargs'` ([#101](https://github.com/Flagsmith/flagsmith-cli/issues/101)) ([8bf7dfc](https://github.com/Flagsmith/flagsmith-cli/commit/8bf7dfcc201b1b32d01a9897a6036f323dda8b1f))
* Clarify flag create command guidance ([#118](https://github.com/Flagsmith/flagsmith-cli/issues/118)) ([2a86ad0](https://github.com/Flagsmith/flagsmith-cli/commit/2a86ad0d9fd3d1ae75799a65b803f9b13b7d1d60))
* Create the installation ID under a lock ([#140](https://github.com/Flagsmith/flagsmith-cli/issues/140)) ([74aa34f](https://github.com/Flagsmith/flagsmith-cli/commit/74aa34f0905fa05cb55a90d3a5ef750ec4429bfe))
* **docker:** Improve Docker build reproducibility and runtime permissions ([#124](https://github.com/Flagsmith/flagsmith-cli/issues/124)) ([f301828](https://github.com/Flagsmith/flagsmith-cli/commit/f3018288cc56817793083e762afe4b9aa2dcb37c))
* **docs:** Command reference hides the sidebar on leaf pages ([#105](https://github.com/Flagsmith/flagsmith-cli/issues/105)) ([a5e139c](https://github.com/Flagsmith/flagsmith-cli/commit/a5e139c8be83acae8ea441fe17bd2c3d53824281))
* Infer project from client-side environment key ([#117](https://github.com/Flagsmith/flagsmith-cli/issues/117)) ([58e96e0](https://github.com/Flagsmith/flagsmith-cli/commit/58e96e074397a71f25549008685c3d92bf8af3d5))
* point self-hosted login errors to the server URL settings ([#132](https://github.com/Flagsmith/flagsmith-cli/issues/132)) ([582255f](https://github.com/Flagsmith/flagsmith-cli/commit/582255f6467f549b784096b5d45ab4772ed20763))
* Reject NaN flag weights ([#119](https://github.com/Flagsmith/flagsmith-cli/issues/119)) ([629ec1f](https://github.com/Flagsmith/flagsmith-cli/commit/629ec1f7f68526bebe6c7ebbe5299d2686002eac))
* Send a null property so percentage-split segments can be created ([#122](https://github.com/Flagsmith/flagsmith-cli/issues/122)) ([e298e9a](https://github.com/Flagsmith/flagsmith-cli/commit/e298e9aeff6777525cd2a5cff32f5b458a57eb4b))


### CI

* Use goreleaser-npm-publisher-action v1.6.0 ([#104](https://github.com/Flagsmith/flagsmith-cli/issues/104)) ([3aea696](https://github.com/Flagsmith/flagsmith-cli/commit/3aea696a9c7fa17dd88dcd5f6d1abc62b9d745f5))


### Dependency Updates

* Update evg4b/goreleaser-npm-publisher-action action to v1.7.0 ([#138](https://github.com/Flagsmith/flagsmith-cli/issues/138)) ([8f2d025](https://github.com/Flagsmith/flagsmith-cli/commit/8f2d0252229ca03ada90afd6e71e80963c9a8fe9))
* update module github.com/flagsmith/flagsmith-go-client/v5 to v5.3.0 ([#108](https://github.com/Flagsmith/flagsmith-cli/issues/108)) ([476ba5d](https://github.com/Flagsmith/flagsmith-cli/commit/476ba5d86a22bbbb89f5a20d20968373e8faf0c5))
* update module github.com/flagsmith/flagsmith-go-client/v5 to v5.4.0 ([#112](https://github.com/Flagsmith/flagsmith-cli/issues/112)) ([24558fc](https://github.com/Flagsmith/flagsmith-cli/commit/24558fccba25310f2d78a19567d8e53ec4137aa4))
* update module github.com/flagsmith/flagsmith-go-client/v5 to v5.6.0 ([#113](https://github.com/Flagsmith/flagsmith-cli/issues/113)) ([0bc713b](https://github.com/Flagsmith/flagsmith-cli/commit/0bc713b6fb64b68fceb8eca5a44cac3e8e9b5694))
* update module github.com/flagsmith/flagsmith-go-client/v5 to v5.7.0 ([#115](https://github.com/Flagsmith/flagsmith-cli/issues/115)) ([463b611](https://github.com/Flagsmith/flagsmith-cli/commit/463b611caea904ce8c4590217819e9542b9b0acb))
* update module golang.org/x/net to v0.60.0 [security] ([#109](https://github.com/Flagsmith/flagsmith-cli/issues/109)) ([2fac549](https://github.com/Flagsmith/flagsmith-cli/commit/2fac549dce08d7458f7c5bf03e33d46d61340157))
* update module golang.org/x/net to v0.62.0 [security] ([#111](https://github.com/Flagsmith/flagsmith-cli/issues/111)) ([3a0acfc](https://github.com/Flagsmith/flagsmith-cli/commit/3a0acfcef3f90a961966b097abc6215dfc304e36))
* Update module golang.org/x/net to v0.64.0 [SECURITY] ([#131](https://github.com/Flagsmith/flagsmith-cli/issues/131)) ([f1c1f79](https://github.com/Flagsmith/flagsmith-cli/commit/f1c1f794e34295c7a566b48c7a4ed3e3038520b5))


### Refactoring

* Lock Flagsmith on Flagsmith refreshes with OS file locks ([#139](https://github.com/Flagsmith/flagsmith-cli/issues/139)) ([4905505](https://github.com/Flagsmith/flagsmith-cli/commit/4905505119ad9e71d9baef2d541b4226423ffc30))


### Other

* Add `CODEOWNERS` ([#32](https://github.com/Flagsmith/flagsmith-cli/issues/32)) ([bad3dbe](https://github.com/Flagsmith/flagsmith-cli/commit/bad3dbe30e23e78e816d31ab7095b77553253332))
* Use the shared Renovate preset ([#130](https://github.com/Flagsmith/flagsmith-cli/issues/130)) ([3129ad1](https://github.com/Flagsmith/flagsmith-cli/commit/3129ad1cd6bca8b00fab40b6ed52e51de18c9626))

## [2.0.0](https://github.com/Flagsmith/flagsmith-cli/compare/v2.0.0-beta.3...v2.0.0) (2026-08-21)


### Features

* Add reason, variant to `flagsmith eval` output ([#74](https://github.com/Flagsmith/flagsmith-cli/issues/74)) ([52d67c3](https://github.com/Flagsmith/flagsmith-cli/commit/52d67c3a5b93de9c45cb81a842d5d7af1a6d9cd5))
* Migrate to the new update-flag contract, and `flag update --weight` ([#92](https://github.com/Flagsmith/flagsmith-cli/issues/92)) ([c0a5cec](https://github.com/Flagsmith/flagsmith-cli/commit/c0a5cec5a540c3b194efd60c3bb31a9210066c8a))


### Bug Fixes

* **auth:** Self-hosted instances dead-end with no usable credential ([#86](https://github.com/Flagsmith/flagsmith-cli/issues/86)) ([777b918](https://github.com/Flagsmith/flagsmith-cli/commit/777b9186fa3838a4e2a1748bad97bf41c04f5e93))
* **install:** Warn when another flagsmith on PATH may shadow the install ([#97](https://github.com/Flagsmith/flagsmith-cli/issues/97)) ([9ad9979](https://github.com/Flagsmith/flagsmith-cli/commit/9ad9979e71127f22dfc7b76e6414ae514ad94e75))


### CI

* Add Renovate configuration ([#72](https://github.com/Flagsmith/flagsmith-cli/issues/72)) ([59772ef](https://github.com/Flagsmith/flagsmith-cli/commit/59772ef4c6146d4558d6413888c50223b61efb7f))
* publish a Homebrew cask on release ([#83](https://github.com/Flagsmith/flagsmith-cli/issues/83)) ([86b189b](https://github.com/Flagsmith/flagsmith-cli/commit/86b189b4833cb07b5dab9403effe0ffb4412da59))
* Publish npm packages ([#96](https://github.com/Flagsmith/flagsmith-cli/issues/96)) ([400d4ef](https://github.com/Flagsmith/flagsmith-cli/commit/400d4ef10e94036d0e9ddf6eb73279ff2cd9a4cb))


### Docs

* Publish the command reference to GitHub Pages ([#100](https://github.com/Flagsmith/flagsmith-cli/issues/100)) ([39ae3cd](https://github.com/Flagsmith/flagsmith-cli/commit/39ae3cdc148fbe7c27bf901e9e1c77a29ce0c391))


### Dependency Updates

* update module golang.org/x/net to v0.56.0 [security] ([#88](https://github.com/Flagsmith/flagsmith-cli/issues/88)) ([110158a](https://github.com/Flagsmith/flagsmith-cli/commit/110158ae584035f9d253c98d195af9b2d1e16f31))
* update module golang.org/x/text to v0.39.0 [security] ([#89](https://github.com/Flagsmith/flagsmith-cli/issues/89)) ([0fcd1d8](https://github.com/Flagsmith/flagsmith-cli/commit/0fcd1d8b620d5401c677d2525bae2278c9c0422b))


### Other

* Graduate to a stable 2.0.0 release ([#98](https://github.com/Flagsmith/flagsmith-cli/issues/98)) ([d7fcce9](https://github.com/Flagsmith/flagsmith-cli/commit/d7fcce9a370ab7c98e71bb801620af4226c5dbc7))

## [2.0.0-beta.3](https://github.com/Flagsmith/flagsmith-cli/compare/v2.0.0-beta.2...v2.0.0-beta.3) (2026-08-11)


### Bug Fixes

* **api:** send a default JSON content type ([#80](https://github.com/Flagsmith/flagsmith-cli/issues/80)) ([21ea585](https://github.com/Flagsmith/flagsmith-cli/commit/21ea585b35698df5d21f746231a193b360d9c89c))

## [2.0.0-beta.2](https://github.com/Flagsmith/flagsmith-cli/compare/v2.0.0-beta.1...v2.0.0-beta.2) (2026-07-31)


### Features

* `flagsmith eval` ([#53](https://github.com/Flagsmith/flagsmith-cli/issues/53)) ([00feae6](https://github.com/Flagsmith/flagsmith-cli/commit/00feae65e312b4350560d5fea8a0dff1cf19cfed))

## [2.0.0-beta.1](https://github.com/Flagsmith/flagsmith-cli/compare/v1.1.0...v2.0.0-beta.1) (2026-07-30)


### ⚠ BREAKING CHANGES

* CLI v2 ([#43](https://github.com/Flagsmith/flagsmith-cli/issues/43))

### Features

* `install.ps1` ([#60](https://github.com/Flagsmith/flagsmith-cli/issues/60)) ([8608fb5](https://github.com/Flagsmith/flagsmith-cli/commit/8608fb58c23753de0b024e80a217a7380c2b2916))
* `install.sh` ([#59](https://github.com/Flagsmith/flagsmith-cli/issues/59)) ([9e65a63](https://github.com/Flagsmith/flagsmith-cli/commit/9e65a63a8a3a3ff6144e6bce8d012d5a2a1897f0))
* CLI v2 ([#43](https://github.com/Flagsmith/flagsmith-cli/issues/43)) ([93ecd2d](https://github.com/Flagsmith/flagsmith-cli/commit/93ecd2d8d2fc8ae88ebae49fe34517de4fc997dd))


### CI

* build release binaries with goreleaser ([#55](https://github.com/Flagsmith/flagsmith-cli/issues/55)) ([0647ea1](https://github.com/Flagsmith/flagsmith-cli/commit/0647ea17361277b083306daf57176af825b355d9))
* configure release-please for the 2.0.0 beta line ([#54](https://github.com/Flagsmith/flagsmith-cli/issues/54)) ([7255b9d](https://github.com/Flagsmith/flagsmith-cli/commit/7255b9d0fd032b95c72b8c88b322179a0a6ce1c6))
* publish multi-arch images to ghcr.io ([#56](https://github.com/Flagsmith/flagsmith-cli/issues/56)) ([ebb84d9](https://github.com/Flagsmith/flagsmith-cli/commit/ebb84d9f42de300c8788a5dcc68b85a84edcbd4d))


### Other

* update copyright holder ([#58](https://github.com/Flagsmith/flagsmith-cli/issues/58)) ([c617925](https://github.com/Flagsmith/flagsmith-cli/commit/c6179254e1e86aec067c1a5866e9e60252563bb6))
