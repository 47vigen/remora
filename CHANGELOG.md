# Changelog

## [0.14.0](https://github.com/47vigen/remora/compare/v0.13.2...v0.14.0) (2026-12-28)


### Features

* **alias:** time limit per member, and leave out slow members ([#133](https://github.com/47vigen/remora/issues/133)) ([becfe1c](https://github.com/47vigen/remora/commit/becfe1cced11cfcb9d37ce320889806d1da4aa5c))

## [0.13.2](https://github.com/47vigen/remora/compare/v0.13.1...v0.13.2) (2026-12-04)


### Bug Fixes

* decode Surplus /api/markets model field and lower cost stickiness threshold to 10% ([#125](https://github.com/47vigen/remora/issues/125)) ([05360df](https://github.com/47vigen/remora/commit/05360df6c9b828c713bbf6f0d682d90ca609b9b5))

## [0.13.1](https://github.com/47vigen/remora/compare/v0.13.0...v0.13.1) (2026-12-04)


### Bug Fixes

* align stats errors, harden Surplus stream settlement, and speed up cold subscription logs ([#123](https://github.com/47vigen/remora/issues/123)) ([7d9f4bc](https://github.com/47vigen/remora/commit/7d9f4bc69051002bbfb33e6bec1c6a80e677db77))

## [0.13.0](https://github.com/47vigen/remora/compare/v0.12.0...v0.13.0) (2026-12-03)


### Features

* **stability:** cooling observability, bounded subscription logs, redaction, and stability pass ([#121](https://github.com/47vigen/remora/issues/121)) ([a7dc2e8](https://github.com/47vigen/remora/commit/a7dc2e861b4f461f85a4354dddacc5aaf92033f6))

## [0.12.0](https://github.com/47vigen/remora/compare/v0.11.0...v0.12.0) (2026-12-03)


### Features

* **keys:** per-provider key routing strategies, 401 disabling, and key cooling ([#119](https://github.com/47vigen/remora/issues/119)) ([0c45fe4](https://github.com/47vigen/remora/commit/0c45fe46fcadc9c4a36b264a94a3047cb4e211d8))

## [0.11.0](https://github.com/47vigen/remora/compare/v0.10.0...v0.11.0) (2026-12-03)


### Features

* **costroute:** cost routing strategy with learned token mix and session stickiness ([#117](https://github.com/47vigen/remora/issues/117)) ([66e34c0](https://github.com/47vigen/remora/commit/66e34c04222c9d1aa2745792892f3af7ec0c2722))

## [0.10.0](https://github.com/47vigen/remora/compare/v0.9.0...v0.10.0) (2026-12-03)


### Features

* **surplus:** native Surplus provider, market worker, real charges, and cooling ([#115](https://github.com/47vigen/remora/issues/115)) ([9e57973](https://github.com/47vigen/remora/commit/9e5797337b4585725dd36a8fd0eb694266cac3c2))

## [0.9.0](https://github.com/47vigen/remora/compare/v0.8.0...v0.9.0) (2026-12-03)


### Features

* **cost:** true actual and list-price cost ([#113](https://github.com/47vigen/remora/issues/113)) ([e1c38af](https://github.com/47vigen/remora/commit/e1c38af45e3f018e99b00192d158a1a862f858cd))

## [0.8.0](https://github.com/47vigen/remora/compare/v0.7.4...v0.8.0) (2026-11-24)


### Dependencies and engines

* engines and dependencies to latest ([#107](https://github.com/47vigen/remora/issues/107)) ([bfc5aaa](https://github.com/47vigen/remora/commit/bfc5aaac57a10a098d275126cc4763b5b2a310dd))


### Chores

* **release:** release engines and dependencies as 0.8.0 ([#109](https://github.com/47vigen/remora/issues/109)) ([5607ed0](https://github.com/47vigen/remora/commit/5607ed0d352c3716d53277a07afac6ed4aba4a9a))

## [0.7.4](https://github.com/47vigen/remora/compare/v0.7.3...v0.7.4) (2026-11-24)


### Bug Fixes

* **cooling:** follow error rows on a tail of their own again ([#104](https://github.com/47vigen/remora/issues/104)) ([67b2391](https://github.com/47vigen/remora/commit/67b23918cd80937137c873a171e965a6371e95f6))

## [0.7.3](https://github.com/47vigen/remora/compare/v0.7.2...v0.7.3) (2026-11-24)


### Bug Fixes

* **accounts:** reconcile availability changes outside the quota round ([#102](https://github.com/47vigen/remora/issues/102)) ([40b399f](https://github.com/47vigen/remora/commit/40b399f8e2ed3a49b4cc8183e2f358d84c9e2caa))

## [0.7.2](https://github.com/47vigen/remora/compare/v0.7.1...v0.7.2) (2026-11-24)


### Bug Fixes

* stats from a rollup; bounded, content-free engine reads; tail and subscription-member fixes ([#100](https://github.com/47vigen/remora/issues/100)) ([ffebda1](https://github.com/47vigen/remora/commit/ffebda193099103991f44daed55ac6c130101f69))

## [0.7.1](https://github.com/47vigen/remora/compare/v0.7.0...v0.7.1) (2026-11-19)


### Bug Fixes

* **e2e:** restart remora with compose up in the drain test ([#98](https://github.com/47vigen/remora/issues/98)) ([63a36b5](https://github.com/47vigen/remora/commit/63a36b5db38a416293445317b19a3d68db7395f6))

## [0.7.0](https://github.com/47vigen/remora/compare/v0.6.1...v0.7.0) (2026-11-19)


### ⚠ BREAKING CHANGES

* **web:** panel review fixes; paged quota list ([#96](https://github.com/47vigen/remora/issues/96))

### Features

* **api:** scoped, expiring API tokens and an audit log ([#95](https://github.com/47vigen/remora/issues/95)) ([f569f54](https://github.com/47vigen/remora/commit/f569f54c1e8293bbc70c329c4c1f4bcec658fdfa))


### Bug Fixes

* harden auth, supervision, cooling, drain and the store ([#94](https://github.com/47vigen/remora/issues/94)) ([a993d48](https://github.com/47vigen/remora/commit/a993d48882820833da0539be1967dd6f4bc76c25))
* **web:** panel review fixes; paged quota list ([#96](https://github.com/47vigen/remora/issues/96)) ([a90a072](https://github.com/47vigen/remora/commit/a90a072b98ee0adef3a031b566ae6d63c79e133a))


### Dependencies and engines

* bump the toolchain, modules, web packages, images and CI ([#92](https://github.com/47vigen/remora/issues/92)) ([ab7a905](https://github.com/47vigen/remora/commit/ab7a90598f1d7f41f54d9300ff5918b58a54fe44))
* **engines:** bifrost transports/v2.5.1 and cliproxyapi v8.0.77 ([#93](https://github.com/47vigen/remora/issues/93)) ([0a81400](https://github.com/47vigen/remora/commit/0a814006c8775cd8fd71aa8966d2aab10d971bce))

## [0.6.1](https://github.com/47vigen/remora/compare/v0.6.0...v0.6.1) (2026-11-02)


### Bug Fixes

* **logs,stats:** live tail replay and flapping; cheaper overview stats ([#85](https://github.com/47vigen/remora/issues/85)) ([2c8de27](https://github.com/47vigen/remora/commit/2c8de27301c46f1c017ec56c650e9bdad3550fce))


### Dependencies and engines

* Bump github.com/getkin/kin-openapi ([#76](https://github.com/47vigen/remora/issues/76)) ([2eb3c6d](https://github.com/47vigen/remora/commit/2eb3c6ddf7f3ef802cad63951687d850ea5c11c5))
* Bump oven/bun from 1.4.3 to 1.4.4 in the all group ([#81](https://github.com/47vigen/remora/issues/81)) ([7084564](https://github.com/47vigen/remora/commit/7084564aaf17c8a29c9037676d69c086cb35cd2b))
* Bump the all group across 1 directory with 9 updates ([#79](https://github.com/47vigen/remora/issues/79)) ([1b0ff5b](https://github.com/47vigen/remora/commit/1b0ff5bf3f49ac97d8244471bc960df626df9a77))
* Bump the all group in /web with 3 updates ([#83](https://github.com/47vigen/remora/issues/83)) ([12475ad](https://github.com/47vigen/remora/commit/12475adbd884517b46bb42766953fe9d0f3c1856))
* Bump the all group with 3 updates ([#82](https://github.com/47vigen/remora/issues/82)) ([d48631a](https://github.com/47vigen/remora/commit/d48631a555aca221af9a9d402b06af9e5317e191))
* **engines:** bump bifrost to transports/v2.4.0 and cliproxyapi to v8.0.51 ([#84](https://github.com/47vigen/remora/issues/84)) ([05dfad3](https://github.com/47vigen/remora/commit/05dfad3acd45191321b3e384590a359f198556c1))

## [0.6.0](https://github.com/47vigen/remora/compare/v0.5.5...v0.6.0) (2026-10-20)


### Features

* **image:** nginx in front serves the console; remora keeps the API ([#74](https://github.com/47vigen/remora/issues/74)) ([7f96fd4](https://github.com/47vigen/remora/commit/7f96fd4bf9e87370c38cb55c49c73a1a79a4331c))

## [0.5.5](https://github.com/47vigen/remora/compare/v0.5.4...v0.5.5) (2026-10-20)


### Bug Fixes

* **mcp:** acknowledge subscriptions/listen and accept a header-less cancel ([#71](https://github.com/47vigen/remora/issues/71)) ([799876f](https://github.com/47vigen/remora/commit/799876fa432d61639383e133cd309f8ab35f44ac))
* **serve:** log engine lines at their own level; steady two flaky tests ([#72](https://github.com/47vigen/remora/issues/72)) ([449eba2](https://github.com/47vigen/remora/commit/449eba2c7264977367a14bca26f9ac429b372d5b))

## [0.5.4](https://github.com/47vigen/remora/compare/v0.5.3...v0.5.4) (2026-10-19)


### Bug Fixes

* **mcp:** keep subscriptions/listen streams alive with SSE comments ([#69](https://github.com/47vigen/remora/issues/69)) ([53460df](https://github.com/47vigen/remora/commit/53460df1849141f20479fcf18d76f5a356056380))

## [0.5.3](https://github.com/47vigen/remora/compare/v0.5.2...v0.5.3) (2026-10-17)


### Performance

* **engine:** log in to the front door once instead of Basic auth per call ([#67](https://github.com/47vigen/remora/issues/67)) ([b69f191](https://github.com/47vigen/remora/commit/b69f1913977c541c7c3c51bd6889fec33a52b8f2))

## [0.5.2](https://github.com/47vigen/remora/compare/v0.5.1...v0.5.2) (2026-10-17)


### Bug Fixes

* **serve:** exit within Docker's stop grace period ([#65](https://github.com/47vigen/remora/issues/65)) ([14b0503](https://github.com/47vigen/remora/commit/14b05031fdc756f1713d60bd55b046b289f1962f))

## [0.5.1](https://github.com/47vigen/remora/compare/v0.5.0...v0.5.1) (2026-10-17)


### Bug Fixes

* **accounts:** fail refused logins, mark no-project accounts out of the pool ([#61](https://github.com/47vigen/remora/issues/61)) ([2f00b56](https://github.com/47vigen/remora/commit/2f00b56048cf48703076313076296a7a2aa7af7b))

## [0.5.0](https://github.com/47vigen/remora/compare/v0.4.2...v0.5.0) (2026-10-17)


### Features

* **quota:** tell a provider-suspended account from one that must sign in ([#62](https://github.com/47vigen/remora/issues/62)) ([c414642](https://github.com/47vigen/remora/commit/c4146426d4c504c9026ce4849ff8112885f17b87))

## [0.4.2](https://github.com/47vigen/remora/compare/v0.4.1...v0.4.2) (2026-10-16)


### Bug Fixes

* **web:** stop doubling the provider in alias member options ([#59](https://github.com/47vigen/remora/issues/59)) ([e65c8fe](https://github.com/47vigen/remora/commit/e65c8fed30d81947ddd90076504b400da68905c9))

## [0.4.1](https://github.com/47vigen/remora/compare/v0.4.0...v0.4.1) (2026-10-16)


### Bug Fixes

* **web:** accept "/" in alias names, as the server does ([#57](https://github.com/47vigen/remora/issues/57)) ([ada75e5](https://github.com/47vigen/remora/commit/ada75e5f69e706475ed45544de7f64e5e2185414))

## [0.4.0](https://github.com/47vigen/remora/compare/v0.3.0...v0.4.0) (2026-10-16)


### Features

* **web:** panel review after quota, routing and MCP ([#54](https://github.com/47vigen/remora/issues/54)) ([f8e075a](https://github.com/47vigen/remora/commit/f8e075a2d05dd9ad012e74d40e7ed85afe159938))


### Performance

* **engine:** front-door routing rules cost 22 µs, not 103 µs ([#53](https://github.com/47vigen/remora/issues/53)) ([cd20f08](https://github.com/47vigen/remora/commit/cd20f08420f1c21c1cef61bca91053ae01b1546f))

## [0.3.0](https://github.com/47vigen/remora/compare/v0.2.1...v0.3.0) (2026-10-16)


### ⚠ BREAKING CHANGES

* a remora.yaml or API "strategy: round-robin" now rotates through the live members; aliases stored by earlier versions were migrated to "random", which keeps their behaviour.
* a remora.yaml or API "strategy: round-robin" now rotates through the live members; aliases stored by earlier versions were migrated to "random", which keeps their behaviour.

### Features

* account quota monitoring and the Quota page ([#49](https://github.com/47vigen/remora/issues/49)) ([e0b5f42](https://github.com/47vigen/remora/commit/e0b5f42c72825741f2194d36aeadcb62d7032564))
* MCP server for operating remora from an agent ([#52](https://github.com/47vigen/remora/issues/52)) ([753f754](https://github.com/47vigen/remora/commit/753f7547d1ce76f94412088c35adf025b918f33e))
* routing strategies per alias and per account pool ([#51](https://github.com/47vigen/remora/issues/51)) ([b494a13](https://github.com/47vigen/remora/commit/b494a139fb76556b4ccc766a1119ae752c8f17df))

## [0.2.1](https://github.com/47vigen/remora/compare/v0.2.0...v0.2.1) (2026-10-16)


### Performance

* account affinity, thinking levels, front-door fallback and reasoning fixes, pool health ([#47](https://github.com/47vigen/remora/issues/47)) ([3eabf4c](https://github.com/47vigen/remora/commit/3eabf4cd8b69852815e87c6d706b4b5ebb6d4bb1))
* load harness, gateway config and engine settings ([#43](https://github.com/47vigen/remora/issues/43)) ([d36d5af](https://github.com/47vigen/remora/commit/d36d5affb70cd838b56bd3698d785f91e321cf5b))
* **proxy:** hot path — snapshot, one-pass scan, SSE batching, leak fix ([#46](https://github.com/47vigen/remora/issues/46)) ([97b740a](https://github.com/47vigen/remora/commit/97b740a0291955c18df687543cddefee798a9d36))


### Dependencies and engines

* **engines:** bump cliproxyapi to v8.0.31 ([#44](https://github.com/47vigen/remora/issues/44)) ([a6cff60](https://github.com/47vigen/remora/commit/a6cff60ebaab2f94876f6ca2d8e6cdb1547e80c9))

## [0.2.0](https://github.com/47vigen/remora/compare/v0.1.5...v0.2.0) (2026-10-15)


### Features

* **alias:** round-robin strategy; warn on imported members no account serves ([#41](https://github.com/47vigen/remora/issues/41)) ([6401355](https://github.com/47vigen/remora/commit/6401355ecda98e97e5c1dcce394b31e09f4431ac))
* redesign the console ([#37](https://github.com/47vigen/remora/issues/37)) ([f731f56](https://github.com/47vigen/remora/commit/f731f56a3899e775427f3d6fb41c6c9cbfedbe5e))


### Bug Fixes

* **accounts:** nudge the engine when an imported credential lists no models ([#40](https://github.com/47vigen/remora/issues/40)) ([c8d0bf5](https://github.com/47vigen/remora/commit/c8d0bf51884a3e9d2ccb5fc1da4b7fd04094c8f1))
* **config:** apply a remora.yaml in one transaction ([#39](https://github.com/47vigen/remora/issues/39)) ([45ddd6b](https://github.com/47vigen/remora/commit/45ddd6b2125347ba6662b198ab80175b8c361b0d))
* **cooling:** keep log-tail rows for slow subscribers and long requests ([#38](https://github.com/47vigen/remora/issues/38)) ([a7f56ad](https://github.com/47vigen/remora/commit/a7f56ad173099e13aab5932bd90c996d7ca19b90)), closes [#12](https://github.com/47vigen/remora/issues/12) [#13](https://github.com/47vigen/remora/issues/13)

## [0.1.5](https://github.com/47vigen/remora/compare/v0.1.4...v0.1.5) (2026-10-15)


### Bug Fixes

* panel walkthrough against a real deployment ([#35](https://github.com/47vigen/remora/issues/35)) ([6eb735a](https://github.com/47vigen/remora/commit/6eb735aba5d5145751f719175b379f610251ef0a))

## [0.1.4](https://github.com/47vigen/remora/compare/v0.1.3...v0.1.4) (2026-10-15)


### Bug Fixes

* **import:** drop what OmniRoute itself would not serve ([#29](https://github.com/47vigen/remora/issues/29)) ([0ec227c](https://github.com/47vigen/remora/commit/0ec227c75edab374d3fb9bccf4611f3ca9869c5a))
* serve subscription members and OpenCode Go requests ([#31](https://github.com/47vigen/remora/issues/31)) ([7666f33](https://github.com/47vigen/remora/commit/7666f33d29312e859988a104366635b6ecf63d27))

## [0.1.3](https://github.com/47vigen/remora/compare/v0.1.2...v0.1.3) (2026-10-15)


### Bug Fixes

* **alias:** let an alias be named like a provider model ([#27](https://github.com/47vigen/remora/issues/27)) ([0a1c93f](https://github.com/47vigen/remora/commit/0a1c93fc08d603ba74a54a6c965b1d18a780090a))

## [0.1.2](https://github.com/47vigen/remora/compare/v0.1.1...v0.1.2) (2026-10-15)


### Bug Fixes

* **import:** opencode-go is a front-door builtin ([#25](https://github.com/47vigen/remora/issues/25)) ([7e3490a](https://github.com/47vigen/remora/commit/7e3490a1bc5d88bfdf1bfee19997272957795c4e))

## [0.1.1](https://github.com/47vigen/remora/compare/v0.1.0...v0.1.1) (2026-10-15)


### Bug Fixes

* **import:** map OmniRoute's opencode, opencode-go and soniox providers ([#22](https://github.com/47vigen/remora/issues/22)) ([56996a3](https://github.com/47vigen/remora/commit/56996a3beb8c247094bd03f98e5797fbe6862d29))

## 0.1.0 (2026-10-15)


### Features

* **accounts:** subscription accounts, cooling and dropped params (plan 03) ([#8](https://github.com/47vigen/remora/issues/8)) ([087421a](https://github.com/47vigen/remora/commit/087421a362667e9c0f5134ebbd60479730c918e8))
* **api:** management API, remora.yaml and OmniRoute import (plan 05) ([#10](https://github.com/47vigen/remora/issues/10)) ([ee6fc7b](https://github.com/47vigen/remora/commit/ee6fc7b1e79c3edc49ea9ba72460c859e756f104))
* foundation — store, supervisor, image and e2e harness (plan 01) ([#3](https://github.com/47vigen/remora/issues/3)) ([05f737a](https://github.com/47vigen/remora/commit/05f737a59d70aa4aca8dc1ffb2ec8ba7f3f56432))
* inference core: store, reconcile, /v1 proxy and apply (plan 02) ([#5](https://github.com/47vigen/remora/issues/5)) ([75c829b](https://github.com/47vigen/remora/commit/75c829bd71d6482df4c8b04b3502c1e33c01c5b8))
* **soniox:** speech-to-text adapter and speaker patch (plan 04) ([#9](https://github.com/47vigen/remora/issues/9)) ([c15efdd](https://github.com/47vigen/remora/commit/c15efdde0e44e4f38565a1064fd3f4b76b085377))
* **web:** web console embedded in the binary (plan 06) ([#11](https://github.com/47vigen/remora/issues/11)) ([7b1ece9](https://github.com/47vigen/remora/commit/7b1ece90af54ff18b5ad96cbc1fd57a6bb321ae8))


### Dependencies and engines

* **engines:** bump cliproxyapi to v8.0.30 ([#20](https://github.com/47vigen/remora/issues/20)) ([5a177f7](https://github.com/47vigen/remora/commit/5a177f7365365c0b03f6d3cea3720f0e63bcf6ce))
