# Changelog

All notable changes to sqi are documented here.
Format follows [Conventional Commits](https://www.conventionalcommits.org/) and
[Keep a Changelog](https://keepachangelog.com/) conventions.

> This file is generated from the Conventional Commits history by
> [git-cliff](https://git-cliff.org). Do not edit it by hand — to change an
> entry, change the commit message. Regenerate with `make changelog` (see
> `docs/development.md`). It is refreshed during release prep and again by the
> release workflow, which bundles it into the release archives.

## [0.6.0] — 2026-12-21


### Bug Fixes

- **openjd:** Close seven OpenJD conformance gaps found by the job fixtures ([#308](https://github.com/uberware/sqi/issues/308)) ([1f6137a](https://github.com/uberware/sqi/commit/1f6137a8fa2dae0b6d755e777d4b8c18998c5a01))
- **openjd:** Leave literal paths unresolved in host-context checks ([#310](https://github.com/uberware/sqi/issues/310)) ([56f4ab5](https://github.com/uberware/sqi/commit/56f4ab5a3bf4f05c23231c0503ac708966e1aeee))
- **openjd:** Decode the full string escape table and read CR line breaks as LF ([#311](https://github.com/uberware/sqi/issues/311)) ([d72c783](https://github.com/uberware/sqi/commit/d72c783cc51509467030f4d1a7a5d729fd38a7d8))
- **openjd:** Refuse a control character in a re_sub replacement ([#314](https://github.com/uberware/sqi/issues/314)) ([3ac877a](https://github.com/uberware/sqi/commit/3ac877a0f408b5691f5d77c14c8062e3ae202933))
- **openjd:** Refuse a NUL character in repr_sh ([#315](https://github.com/uberware/sqi/issues/315)) ([423274c](https://github.com/uberware/sqi/commit/423274c32cc6e1f0963764260725c75eb7334afd))
- **openjd:** Accept Hangul syllable names and name aliases in \N{name} ([#316](https://github.com/uberware/sqi/issues/316)) ([032cc87](https://github.com/uberware/sqi/commit/032cc875e02494ead6a5b62453d3256ebc62ee59))
- **openjd:** Type round and int ** int by a known argument when the other is unresolved ([#318](https://github.com/uberware/sqi/issues/318)) ([2fbd9e7](https://github.com/uberware/sqi/commit/2fbd9e7d1be81eadda03511cd444ff21713d9574))
- **scheduler:** Close the bad-worker protection review leftovers ([#320](https://github.com/uberware/sqi/issues/320)) ([ed00a14](https://github.com/uberware/sqi/commit/ed00a147e03bc455f253d00c4cf8b5c82a24aabd))
- **scheduler:** Read hand-backs from a worker-only field, never the failure message ([#321](https://github.com/uberware/sqi/issues/321)) ([0e9f06d](https://github.com/uberware/sqi/commit/0e9f06d842a7c735e17282fcc7903e15dbe53dae))
- **openjd:** Follow the spec for range expressions and raise the EXPR operation-limit ceiling ([#323](https://github.com/uberware/sqi/issues/323)) ([7a18cf8](https://github.com/uberware/sqi/commit/7a18cf846bbdf6fb776fc9886fadede7c37cf133))
- **expr:** Bound the program a regular expression compiles to ([#324](https://github.com/uberware/sqi/issues/324)) ([12f74e0](https://github.com/uberware/sqi/commit/12f74e033afa9a41da9785b412629fa566675bf6))
- **expr:** Bound the work a regular expression match does ([#325](https://github.com/uberware/sqi/issues/325)) ([33e3d28](https://github.com/uberware/sqi/commit/33e3d28ade491db49d3666923b8a824252eb3d29))
- **expr:** Type union-typed values one member at a time and unify list membership ([#331](https://github.com/uberware/sqi/issues/331)) ([e32ca7c](https://github.com/uberware/sqi/commit/e32ca7c696c0c9ffe28f12d256e8553b1391ad3f))
- **openjd:** Refuse non-string scalars, empty descriptions and modeless cancelations, and render numeric strings ([#332](https://github.com/uberware/sqi/issues/332)) ([7bd2e06](https://github.com/uberware/sqi/commit/7bd2e06a47e3bf3ce79f3380d548580dd7ca4a01))
- **expr:** Bound regex thread memory, charge membership like equality, and stop phase-3 evaluation on cancel or action timeout ([#333](https://github.com/uberware/sqi/issues/333)) ([32c777e](https://github.com/uberware/sqi/commit/32c777e33984ee62588c69a26aeacdb306ff42f7))
- **worker:** Re-register a restarted worker whose registration was lost, and refuse a second process with the same ID ([#334](https://github.com/uberware/sqi/issues/334)) ([7e40c09](https://github.com/uberware/sqi/commit/7e40c0933a3dfdccab0746ab8c11884363662e8a))
- **expr:** Type union index and slice bounds member-wise, drop nulltype when indexing a list, and read a None slice bound as absent ([#335](https://github.com/uberware/sqi/issues/335)) ([bf36c69](https://github.com/uberware/sqi/commit/bf36c6997ed6c2c845c4f862d69a396baa629b80))
- **scheduler:** Refresh the workers gauge off the worker consumer, and keep the throwaway PostgreSQL cluster on tmpfs ([#336](https://github.com/uberware/sqi/issues/336)) ([a044f5e](https://github.com/uberware/sqi/commit/a044f5e282484230eede1c6db026cd93ee562747))
- **openjd:** Type Task.RawParam of a PATH task parameter as string and check host-requirement values after resolution ([#337](https://github.com/uberware/sqi/issues/337)) ([0b22484](https://github.com/uberware/sqi/commit/0b22484529d73b9eb30572f8b9d1a67ec4b607e8))
- **openjd:** Check environment descriptions, and score a job fixture whose OS requirement excludes the host as not applicable ([#339](https://github.com/uberware/sqi/issues/339)) ([d7d490a](https://github.com/uberware/sqi/commit/d7d490a4c01e28aa96a3d56df7a6737cddaf9881))
- **openjd:** Keep a YAML scalar's kind, print template FLOAT numbers as Python repr, and resolve job names at submission ([#340](https://github.com/uberware/sqi/issues/340)) ([91c3d3c](https://github.com/uberware/sqi/commit/91c3d3ce57af576a193066c5096bfa22e175b352))
- **openjd:** Bind a FLOAT parameter submitted as a JSON number as Python repr ([#341](https://github.com/uberware/sqi/issues/341)) ([ef5a07b](https://github.com/uberware/sqi/commit/ef5a07b03a2d32a4c95d6263e5b41a151cf233a7))
- **openjd:** Keep an EXPR float literal's source spelling (§1.3.4) ([#342](https://github.com/uberware/sqi/issues/342)) ([0f4d04b](https://github.com/uberware/sqi/commit/0f4d04b7f0f1a4d36a20e31d293988c8344da961))
- **store:** Export SQLite WAL checkpoint metrics, add an opt-in WAL size limit, and judge the load harness's WAL finding on checkpoints ([#345](https://github.com/uberware/sqi/issues/345)) ([a352bee](https://github.com/uberware/sqi/commit/a352beee76279cfaeffff94664bf82366407968f))
- **store:** Let SQLite's automatic checkpoint run after single-statement writes and apply SQLite pragmas to every connection ([#346](https://github.com/uberware/sqi/issues/346)) ([59e440d](https://github.com/uberware/sqi/commit/59e440d1fbe0291f7de3435d6b76bddf08a2ba40))
- **store:** Apply review fixes to the SQLite single-row write path and DSN pragmas ([#347](https://github.com/uberware/sqi/issues/347)) ([e5facec](https://github.com/uberware/sqi/commit/e5faceca7c06281cea254e3a28b1f3e5ca37eea9))
- Keep job-parameter errors stable, export ParameterValue, retry preset library server errors and tidy the worker page's EXPR limits ([#348](https://github.com/uberware/sqi/issues/348)) ([bf260f6](https://github.com/uberware/sqi/commit/bf260f6998e56c8d508b6ad480381b5bf7c34604))
- **worker:** Ignore a repeated assignment of a running attempt and count a task finishing its onExit as completed at shutdown ([#349](https://github.com/uberware/sqi/issues/349)) ([497b60d](https://github.com/uberware/sqi/commit/497b60dc77b1b6d87d9a81a516e1838b5d6b5a5c))
- **loadtest:** Total lease transactions from their outcomes, build every lease reply in one place and correct the worker-removal locking docs ([#350](https://github.com/uberware/sqi/issues/350)) ([6a3381b](https://github.com/uberware/sqi/commit/6a3381b9626e597334674a7b18df343dae231542))
- **store:** Keep a worker that still holds a task out of offline retention and lock its row before the delete ([#351](https://github.com/uberware/sqi/issues/351)) ([ee593ed](https://github.com/uberware/sqi/commit/ee593ed04ec9f4525d551df7a0ee9f8cfbdd450b))
- **scheduler:** Reclaim the task of a worker leased to while offline once it goes silent ([#352](https://github.com/uberware/sqi/issues/352)) ([564945a](https://github.com/uberware/sqi/commit/564945a3ca55e98a076f3e53ea85cc4fe0966447))


### CI

- Retry the Windows ffmpeg install and fail when it never arrives ([#304](https://github.com/uberware/sqi/issues/304)) ([379678f](https://github.com/uberware/sqi/commit/379678f7a2ff5edbd229e95054159a8c15fc2301))


### Documentation

- **load:** Record 10,000-worker figures on PostgreSQL ([#330](https://github.com/uberware/sqi/issues/330)) ([bf2c963](https://github.com/uberware/sqi/commit/bf2c963605a734ae36cf541d93105bc03735459a))
- **architecture:** Add the lock-order rows for the worker and ephemeral-worker deletes ([#356](https://github.com/uberware/sqi/issues/356)) ([3b291cf](https://github.com/uberware/sqi/commit/3b291cfa36b1438e7058a7bc2124a2dcaa60fccb))


### Features

- **sdk:** Add sqi job wait and sqi job watch over a per-job WebSocket subject ([#312](https://github.com/uberware/sqi/issues/312)) ([a5e395c](https://github.com/uberware/sqi/commit/a5e395c0264d4c89b2e1c12054041f6f39a33a09))
- **ws:** Order job pushes by a monotonic stamp and signal missed pushes ([#317](https://github.com/uberware/sqi/issues/317)) ([1c37ea9](https://github.com/uberware/sqi/commit/1c37ea98317b8432fc52b97b7ec4a37f79c48e92))
- **loadtest:** Report first leases per job class and document the dispatch order ([#319](https://github.com/uberware/sqi/issues/319)) ([70a9d41](https://github.com/uberware/sqi/commit/70a9d41fa62b904513f50047fe65dae04435d9e5))
- Color-coded job labels ([#338](https://github.com/uberware/sqi/issues/338)) ([3a4c514](https://github.com/uberware/sqi/commit/3a4c5140065103f6db1eed80db2149a2c9eba871))
- Show each worker's EXPR limits, withheld reason and extensions in the API, web UI and Python SDK ([#343](https://github.com/uberware/sqi/issues/343)) ([eff0348](https://github.com/uberware/sqi/commit/eff034822a3d01871398fb3a2f8d6ebbf3859ec9))
- **worker:** Show environment onEnter/onExit output in the task log and run onExit before the final status ([#344](https://github.com/uberware/sqi/issues/344)) ([1a20dd1](https://github.com/uberware/sqi/commit/1a20dd1ffaa7c7f06a4bd5a808b8b3128d3699c3))


### Testing

- **integration:** Sample the Windows stall test every 2s so one clock tick cannot reset it ([#306](https://github.com/uberware/sqi/issues/306)) ([9fc4aaa](https://github.com/uberware/sqi/commit/9fc4aaa08b499ecacbdaca949da9d956f468df28))
- **conformance:** Score the OpenJD base/jobs and EXPR/jobs fixtures through a real server and workers ([#307](https://github.com/uberware/sqi/issues/307)) ([13a382c](https://github.com/uberware/sqi/commit/13a382c6097581636c25cb28b016f25964556ef5))
- **executor:** Time the silent-idle stall from the task's first line ([#313](https://github.com/uberware/sqi/issues/313)) ([fd615b8](https://github.com/uberware/sqi/commit/fd615b84ffbc9f7cc2769cf9c3a4467246180220))
- Reserve loopback test ports through testport ([#328](https://github.com/uberware/sqi/issues/328)) ([cc6b2d0](https://github.com/uberware/sqi/commit/cc6b2d020fed0a10dc11f36059012eaa19a577ef))

## [0.5.0] — 2026-12-07


### Bug Fixes

- Lease a multi-queue worker only its own queues' work ([#258](https://github.com/uberware/sqi/issues/258)) ([9f43baa](https://github.com/uberware/sqi/commit/9f43baaed86c974e571ec523704ad1bd354efffc))
- Finish jobs that stalled on an undeliverable lease or an unfinalized cascade ([#259](https://github.com/uberware/sqi/issues/259)) ([ef2e1c0](https://github.com/uberware/sqi/commit/ef2e1c067150bce9223734ecc517dda155390bc2))
- Scope a lease's ready list to the worker before the batch limit ([#260](https://github.com/uberware/sqi/issues/260)) ([988f03f](https://github.com/uberware/sqi/commit/988f03f1863d2b4541c443f40585fe5dc2cd9dfb))
- **openjd:** Reject unknown keys at every template level, and fileFilters outside userInterface ([#261](https://github.com/uberware/sqi/issues/261)) ([ed176d7](https://github.com/uberware/sqi/commit/ed176d7d0babb2aef40afe6d483ae396b985fffc))
- **submitter:** Install into the Documents folder Windows reports, so a redirected one works ([#262](https://github.com/uberware/sqi/issues/262)) ([8a2fa91](https://github.com/uberware/sqi/commit/8a2fa916a3e747f0fd9be5fa975f9825d12e09ec))
- **scheduler:** Wake parked leases after a finished step's dependents are promoted ([#263](https://github.com/uberware/sqi/issues/263)) ([0ff0c53](https://github.com/uberware/sqi/commit/0ff0c53eaf0332ffc19987fd1df0ab47842c1905))
- **scheduler:** Walk ready steps so a lease reaches work behind tasks it cannot take ([#265](https://github.com/uberware/sqi/issues/265)) ([42afe31](https://github.com/uberware/sqi/commit/42afe3153bd3710c02824b5ad7a89ac33d83f4c7))
- **openjd:** Reject job-parameter keys that do not apply to the parameter's type ([#266](https://github.com/uberware/sqi/issues/266)) ([78daf7b](https://github.com/uberware/sqi/commit/78daf7bbb7f13119a7e27bc0220deae42b65fdd8))
- **scheduler:** Hold a lease request from an unregistered worker for the refusal delay ([#278](https://github.com/uberware/sqi/issues/278)) ([c1a8079](https://github.com/uberware/sqi/commit/c1a8079120a50c619e0278ecfb3a79db976e6e3b))
- **ws:** Evict idle replay rings and report replay gaps on subscribe ([#279](https://github.com/uberware/sqi/issues/279)) ([ad193a6](https://github.com/uberware/sqi/commit/ad193a6599947a1ca1344fbf1865aefaab06e310))
- **loadtest:** Refuse a server that speaks another worker protocol version ([#282](https://github.com/uberware/sqi/issues/282)) ([d3a1b1d](https://github.com/uberware/sqi/commit/d3a1b1db5e00cedbae8154d1d86c108b0851b250))
- **scheduler:** Hand off lease wakes one worker at a time ([#283](https://github.com/uberware/sqi/issues/283)) ([85179bf](https://github.com/uberware/sqi/commit/85179bf9b24f9baae4ef7a99830f91c44c6920f9))
- **bus:** Drop acknowledged log chunks and cap SQI_LOGS below the JetStream store ([#284](https://github.com/uberware/sqi/issues/284)) ([0b4c130](https://github.com/uberware/sqi/commit/0b4c130db9862bffb5222a0dd3c392cdce673f6d))
- **worker:** Report a task's exit during the output drain and run the stall tests on macOS ([#287](https://github.com/uberware/sqi/issues/287)) ([0cc28e3](https://github.com/uberware/sqi/commit/0cc28e3acc3c2f43e1f8b8ffd3fefb9de34fcfdc))
- Drop a push to a WebSocket client that disconnects mid-fanout, and log worker staging and path-mapping setup failures ([#288](https://github.com/uberware/sqi/issues/288)) ([60ccc35](https://github.com/uberware/sqi/commit/60ccc3529782e58a706f62159a80479b40c2cc27))
- **api:** Answer 503 instead of panicking when no scheduler is wired ([#292](https://github.com/uberware/sqi/issues/292)) ([10e4850](https://github.com/uberware/sqi/commit/10e4850234a01cac493db80a1637f4c0fc9efa73))
- **discovery:** Move to libp2p/zeroconf to end the responder shutdown race ([#295](https://github.com/uberware/sqi/issues/295)) ([266b658](https://github.com/uberware/sqi/commit/266b658b21801c3415744862a0cb6fb51a6b8fc9))
- **server:** Name the leader from a standby's first answer and harden the HA test harness ([#297](https://github.com/uberware/sqi/issues/297)) ([8169b99](https://github.com/uberware/sqi/commit/8169b992922d77b72ea4fa22e96bf650bec3a35f))
- **worker:** Tell a refused worker why it gets no work ([#299](https://github.com/uberware/sqi/issues/299)) ([831494a](https://github.com/uberware/sqi/commit/831494a3302323f74def54c01d5ef778fad00a56))
- **scheduler:** Hold a worker fault's task off its worker and count a burst of faults as one strike ([#300](https://github.com/uberware/sqi/issues/300)) ([72c6583](https://github.com/uberware/sqi/commit/72c6583c2c23738751806adffcf044a029fc57eb))


### CI

- Retry the Go module download in the Load nightly ([#275](https://github.com/uberware/sqi/issues/275)) ([8e0aa75](https://github.com/uberware/sqi/commit/8e0aa75bac2477cb1eb0f5b89435a6fb884b2572))


### Documentation

- Update the release runbook from the v0.4.0 release ([#256](https://github.com/uberware/sqi/issues/256)) ([d70e0e4](https://github.com/uberware/sqi/commit/d70e0e47215f4db4b624632de1b63d2fdb9cb09e))
- Reword the roadmap to the Phase 5 release themes ([c31f0ee](https://github.com/uberware/sqi/commit/c31f0ee3315d3e02f6090ee70301c29c61fab938))


### Features

- Pause and resume queues from the queue list ([#264](https://github.com/uberware/sqi/issues/264)) ([ffe5091](https://github.com/uberware/sqi/commit/ffe5091a218e446c62adc8a4b964158ef4a5206f))
- **openjd:** Default a job's priority to its queue's ([#267](https://github.com/uberware/sqi/issues/267)) ([3684f41](https://github.com/uberware/sqi/commit/3684f41d113b869161973783795d9eb7b2a0c0fb))
- **web:** Filter and sort a job's tasks by status ([#269](https://github.com/uberware/sqi/issues/269)) ([d58102b](https://github.com/uberware/sqi/commit/d58102b11388573d9b54b3d5813dc00713cb4327))
- Retry every task a worker failed, from the worker page and the SDK ([#270](https://github.com/uberware/sqi/issues/270)) ([141a382](https://github.com/uberware/sqi/commit/141a382bf4ddb06eb5e7f821535af1ac6065f50f))
- An editable note on every job ([#271](https://github.com/uberware/sqi/issues/271)) ([e1c2c53](https://github.com/uberware/sqi/commit/e1c2c53842e8416b4ce0079b8b6429adfe8c0f3a))
- Protect the farm from bad workers ([#277](https://github.com/uberware/sqi/issues/277)) ([bfce34f](https://github.com/uberware/sqi/commit/bfce34f841b82305cf8633cc82c6a3d725da06cf))
- Kill a task that stalls with no CPU time or output ([#281](https://github.com/uberware/sqi/issues/281)) ([09b700b](https://github.com/uberware/sqi/commit/09b700b8304a83219c75b27783654f6a3288b691))
- **proctree:** Read a task tree's CPU time on macOS ([#286](https://github.com/uberware/sqi/issues/286)) ([c5198ad](https://github.com/uberware/sqi/commit/c5198add25c54d7bbbcfb26de1c6a62a7053344e))
- **ws:** Cap the subjects one WebSocket connection may hold ([#291](https://github.com/uberware/sqi/issues/291)) ([d158135](https://github.com/uberware/sqi/commit/d158135c82f9c4b229dff3934cae74afad88cc44))


### Performance

- **store:** Size the PostgreSQL read pool at 16 and export pool wait metrics ([#268](https://github.com/uberware/sqi/issues/268)) ([3548b0e](https://github.com/uberware/sqi/commit/3548b0e99b197b8dcc22629e4ba6c68dbb5cac86))
- **store:** Lock usage pools only after a lease takes its task ([#290](https://github.com/uberware/sqi/issues/290)) ([52d49b4](https://github.com/uberware/sqi/commit/52d49b4a07eaea0436e4f604700a94c42924d321))
- **scheduler:** Mark the tasks lease walks are leasing ([#293](https://github.com/uberware/sqi/issues/293)) ([2449498](https://github.com/uberware/sqi/commit/2449498c12585cca2e7d7bbf634725fa2923d5ee))


### Testing

- **natsclient:** Make the clock-skew give-up test deterministic ([#280](https://github.com/uberware/sqi/issues/280)) ([f4e9ebe](https://github.com/uberware/sqi/commit/f4e9ebe5fdc4e96a0d427d3e9f420aaf69a489d6))
- Fix flaky CI tests and Windows-only test failures ([#285](https://github.com/uberware/sqi/issues/285)) ([8f2a6dd](https://github.com/uberware/sqi/commit/8f2a6dd24b44a132622419beb84676d8ce734305))
- **scheduler:** Give the promotion fan-out scenario time for SQLite lease contention ([#289](https://github.com/uberware/sqi/issues/289)) ([33ae5ce](https://github.com/uberware/sqi/commit/33ae5cedb1706105ffd5a456a5e7616380c1ee97))
- **executor:** Tick the silent-idle stall watch only after the task prints its PID ([#294](https://github.com/uberware/sqi/issues/294)) ([fd416e6](https://github.com/uberware/sqi/commit/fd416e682ed6fa2d26b44174969d7a0717f62279))
- **scheduler:** Wait for the lease walk to defer the task before resolving its mark ([#298](https://github.com/uberware/sqi/issues/298)) ([ca9cc44](https://github.com/uberware/sqi/commit/ca9cc449034d88c5a5f8f44f38335573ac5631d8))

## [0.4.0] — 2026-11-24


### Bug Fixes

- **expr:** Match CPython's center tie-break and RFC 0005's restated coercion ([#124](https://github.com/uberware/sqi/issues/124)) ([f22f3ec](https://github.com/uberware/sqi/commit/f22f3ec9887a7d93180236d9de0b2c7a4c38146a))
- **smoke:** Tolerate Schannel's unknown revocation status in TLS mode ([#128](https://github.com/uberware/sqi/issues/128)) ([31643b7](https://github.com/uberware/sqi/commit/31643b7e067ad31ff15a96fb355eb627b1c9f76e))
- **expr:** Render lists per openjd-specifications #176 ([#133](https://github.com/uberware/sqi/issues/133)) ([87c1368](https://github.com/uberware/sqi/commit/87c13680ed29401c2949af8e0177770c0bf70337))
- **web:** Bump brace-expansion to 5.0.12 for GHSA-mh99-v99m-4gvg ([#147](https://github.com/uberware/sqi/issues/147)) ([67ed8a9](https://github.com/uberware/sqi/commit/67ed8a93a7e22b798c639bf30606ad529a0c7758))
- Close the Windows stage-out junction escape and fix POSIX/Windows parity ([#148](https://github.com/uberware/sqi/issues/148)) ([eca7d2b](https://github.com/uberware/sqi/commit/eca7d2b8e38503bf170fe0c2b033e72690b2d4d0))
- Make store writes and the task and worker lifecycle correct under concurrency ([#158](https://github.com/uberware/sqi/issues/158)) ([1404f77](https://github.com/uberware/sqi/commit/1404f777941175060e90811907fcd11df4726bf2))
- **store:** Store timestamps in a fixed-width, sortable form ([#162](https://github.com/uberware/sqi/issues/162)) ([8ceafee](https://github.com/uberware/sqi/commit/8ceafee5f093599ebe8b4c8bd4a4e0c40108d9f1))
- No console window for submit dialogs, safer launch failures and DCC preset follow-ups ([#179](https://github.com/uberware/sqi/issues/179)) ([9308006](https://github.com/uberware/sqi/commit/9308006003fa760b6bd4ecba631b98c92e2ea35e))
- **worker:** Keep reading task output past a line over 64 KiB ([#182](https://github.com/uberware/sqi/issues/182)) ([b668de8](https://github.com/uberware/sqi/commit/b668de87c67bbd7b39f536c0f0bc3ad159c5971b))
- **ha:** Stop a leader reporting itself the moment its lease authority lapses ([#195](https://github.com/uberware/sqi/issues/195)) ([55ae6e6](https://github.com/uberware/sqi/commit/55ae6e64151697bf862eb3496c575e36873735b9))
- **scheduler:** Resend a cancel to a worker that reports a closed attempt running ([#196](https://github.com/uberware/sqi/issues/196)) ([3395402](https://github.com/uberware/sqi/commit/33954024c80000cf9a551610abf2d58a3ddb0211))
- Send cancels on a per-worker subject and cancel attempts a worker still reports after the store closed or lost them ([#197](https://github.com/uberware/sqi/issues/197)) ([0ce91cb](https://github.com/uberware/sqi/commit/0ce91cb813a978aba665373974a0b55afb8cdb24))
- **worker:** Fail startup on a malformed numeric, duration or boolean environment variable ([#198](https://github.com/uberware/sqi/issues/198)) ([e847089](https://github.com/uberware/sqi/commit/e847089f4b08ab44bbed1c80259954c564bc9ebd))
- **worker:** Decode the config file strictly and keep the file's list on a blank list variable ([#200](https://github.com/uberware/sqi/issues/200)) ([eca0921](https://github.com/uberware/sqi/commit/eca0921bb184ce81399d77ccb0438f882737a883))
- **store:** Work on the symlink-resolved SQLite database file everywhere and refuse a file: URI ([#201](https://github.com/uberware/sqi/issues/201)) ([93a08ac](https://github.com/uberware/sqi/commit/93a08acfa1986e660960736e010bdc04b446f17e))
- **bus:** Retry a guard bucket publish while its stream has no leader ([#210](https://github.com/uberware/sqi/issues/210)) ([0b82c5f](https://github.com/uberware/sqi/commit/0b82c5feca8140dec772dff817a0bd152a776df2))
- Ignore stale job and task WebSocket events, and stamp failure-path rows with server time ([#214](https://github.com/uberware/sqi/issues/214)) ([33acef6](https://github.com/uberware/sqi/commit/33acef6b35abea39b403b50cc60111358a67cae2))
- **scheduler:** Keep a Stop that lands before Run from being lost or racing it ([#216](https://github.com/uberware/sqi/issues/216)) ([df69303](https://github.com/uberware/sqi/commit/df693037280645801dfcab794b7847f60a361762))
- **loadtest:** Return from a stall only once every thread of the process has stopped ([#217](https://github.com/uberware/sqi/issues/217)) ([426d655](https://github.com/uberware/sqi/commit/426d6558336905a537aaae2a478b2827fbb7c9d2))
- **bus:** Log the embedded broker's warnings and errors ([#218](https://github.com/uberware/sqi/issues/218)) ([1d46b1a](https://github.com/uberware/sqi/commit/1d46b1a5b285ee39661ba0d6dcf06a92701b8b29))
- **scheduler:** Judge liveness by how far the consumers have applied their streams (H13f2, H13f3, H13f7) ([#222](https://github.com/uberware/sqi/issues/222)) ([3c66802](https://github.com/uberware/sqi/commit/3c66802d64afa4cf9ea115c957e2cc4ed41cddfe))
- Answer every lease request on a graceful stop and release the broker guard mid-refresh (H13f11, H13f12) ([#223](https://github.com/uberware/sqi/issues/223)) ([3203107](https://github.com/uberware/sqi/commit/320310709c07639b1be37b0a4f7b48e3b7695540))
- **executor:** Start a Windows task suspended so it is in its job before it runs (H13f16) ([#225](https://github.com/uberware/sqi/issues/225)) ([cbd9f36](https://github.com/uberware/sqi/commit/cbd9f36e348cf8fc16de49bd1613f173e34a8d5d))
- **worker:** Contain environment actions and let a cancel or shutdown reach onEnter (H13f17) ([#226](https://github.com/uberware/sqi/issues/226)) ([1619361](https://github.com/uberware/sqi/commit/1619361401a0b9f6b399a742a200d2f44ff4b0dc))
- **worker:** Acknowledge task status reports so a server stop loses no finished work (H13f1, H13f6) ([#233](https://github.com/uberware/sqi/issues/233)) ([716c221](https://github.com/uberware/sqi/commit/716c2210b4e972ce2734f16ec7a1e66f4b83cf30))
- **scheduler:** Wait for a restarted worker's last task statuses before its registration reclaims their attempts (H13f18) ([#234](https://github.com/uberware/sqi/issues/234)) ([f8efa9a](https://github.com/uberware/sqi/commit/f8efa9a0731a05c837c128717a1be4fa8fdbe3f4))
- **worker:** Treat a bare capability tag as true ([#235](https://github.com/uberware/sqi/issues/235)) ([ef97178](https://github.com/uberware/sqi/commit/ef971783e5b71d32d2dd10ade911c6989d864065))
- **scheduler:** Lease nothing to a worker whose credential was revoked, including a request it parked before the revoke (H13f8) ([#236](https://github.com/uberware/sqi/issues/236)) ([e4f29d2](https://github.com/uberware/sqi/commit/e4f29d29cb95c55eca627880bb5e805c5a50d28f))
- Recover the embedded broker, acknowledge log delivery and read the account guard from the stream leader ([#237](https://github.com/uberware/sqi/issues/237)) ([e82fc48](https://github.com/uberware/sqi/commit/e82fc480180cd012b0cf0e532d9044ff8eb73c9a))
- Kill the process trees a killed worker left running before it registers again ([#238](https://github.com/uberware/sqi/issues/238)) ([6a50913](https://github.com/uberware/sqi/commit/6a5091355c98aa81eb1825d69aa7cb9945ac50b0))
- **worker:** Sweep process trees whose environment macOS 27 withholds ([#240](https://github.com/uberware/sqi/issues/240)) ([8a69384](https://github.com/uberware/sqi/commit/8a69384f000181b78ee311bb21b1b3e74cd2e502))
- **submitter:** Use the Maxon-registered Cinema 4D plug-in ID ([#242](https://github.com/uberware/sqi/issues/242)) ([0174c9a](https://github.com/uberware/sqi/commit/0174c9a14e224d047c3b2eea406a52c24d902bd5))
- **scheduler:** Wake a lease request that a submission reaches before it parks ([#243](https://github.com/uberware/sqi/issues/243)) ([4f275be](https://github.com/uberware/sqi/commit/4f275bee799d87a1faa63dabe85ca209ea3f0753))
- Send a queue's pause and resume in schedule order and fix the broker-restart test's publish race ([#248](https://github.com/uberware/sqi/issues/248)) ([bfa9b61](https://github.com/uberware/sqi/commit/bfa9b6105362cea4da59b901f10afed3de034a7e))
- Bound HTTP metric labels, add a worker Docker build target and report cross-compile checks on web-only pull requests ([#250](https://github.com/uberware/sqi/issues/250)) ([330e139](https://github.com/uberware/sqi/commit/330e13982b439e01b601bfa2e457535eea2af88d))
- Count worker uptime from the current process's start ([#251](https://github.com/uberware/sqi/issues/251)) ([45ef0af](https://github.com/uberware/sqi/commit/45ef0aff2b28a28e755e10644320464d22ab50b2))


### Documentation

- Record presets not shipped, add a throttled transfer recipe and update the roadmap ([#192](https://github.com/uberware/sqi/issues/192)) ([7dfd645](https://github.com/uberware/sqi/commit/7dfd6453aac5680e20a436f5774318f1cbe32ea2))
- Clean comments and docs for v0.4.0 and mark settings added since v0.3.0 ([#244](https://github.com/uberware/sqi/issues/244)) ([4c57f5d](https://github.com/uberware/sqi/commit/4c57f5daf4e72e54c5e80e816afcee99fd55bd03))
- Remove unverified and untested caveats from preset readmes and product docs ([#252](https://github.com/uberware/sqi/issues/252)) ([513d5e4](https://github.com/uberware/sqi/commit/513d5e4231e6d62b7b61ad93672a65b022e8f02b))


### Features

- Opt-in broker authentication and per-worker transport identity ([#126](https://github.com/uberware/sqi/issues/126)) ⚠️ BREAKING — workers must be upgraded to match the server. The worker wire protocol (ProtocolVersion 2 → 3) and every worker→server NATS subject changed shape. Upgrade the server first, then workers. ([1a40893](https://github.com/uberware/sqi/commit/1a408933a180918d80bac242756656ce57b16ee2))
- Add opt-in TLS end to end ([#127](https://github.com/uberware/sqi/issues/127)) ([7fcfa46](https://github.com/uberware/sqi/commit/7fcfa46d9180b61e2d25ab333c3bbde8fa8730b3))
- Tiered preset validation harness ([#141](https://github.com/uberware/sqi/issues/141)) ([619ee0f](https://github.com/uberware/sqi/commit/619ee0f6c4df7f754cd6c035c41e423b9276a086))
- **presets:** Validate presets on windows and add a script-powershell built-in ([#151](https://github.com/uberware/sqi/issues/151)) ([55e8fee](https://github.com/uberware/sqi/commit/55e8feef7749423acd6380da63ce2a3d75144600))
- Windows service manager integration ([#152](https://github.com/uberware/sqi/issues/152)) ([7fbc428](https://github.com/uberware/sqi/commit/7fbc4284cf189de8db732b353c00d21305d56ef5))
- Built in sequence products for python and platform specific shells ([#155](https://github.com/uberware/sqi/issues/155)) ([336f29d](https://github.com/uberware/sqi/commit/336f29d614bb8b83f368a037780aed711a758b95))
- **store:** PostgreSQL state store ([#167](https://github.com/uberware/sqi/issues/167)) ([a2d10d2](https://github.com/uberware/sqi/commit/a2d10d223b968d51d399ce40543275434a351bd8))
- **store:** Backup, restore, upgrade and SQLite to PostgreSQL copy ([#170](https://github.com/uberware/sqi/issues/170)) ([2cf23e4](https://github.com/uberware/sqi/commit/2cf23e41baf0fd7fb7aa2fd0a443b66cd2643450))
- Standalone renderer presets ([#172](https://github.com/uberware/sqi/issues/172)) ([111f364](https://github.com/uberware/sqi/commit/111f3648c026dac0bace34c54afa44cc9587182a))
- Cinema 4d, 3ds max, after effects and blender view layer presets, with reference-matching task chunking ([#173](https://github.com/uberware/sqi/issues/173)) ([54f7eff](https://github.com/uberware/sqi/commit/54f7efff716918e4cb901cdb72a9ebc511cef5c0))
- DCC submit dialogs, worker command defaults and real-application preset tests ([#176](https://github.com/uberware/sqi/issues/176)) ([b03a94d](https://github.com/uberware/sqi/commit/b03a94dfb6037e58982846e6cd7e466c0172e3bf))
- SQI_LOG_CHECKS extension and twelve DCC presets ([#185](https://github.com/uberware/sqi/issues/185)) ([c1da03d](https://github.com/uberware/sqi/commit/c1da03dae67df4dc1aeaa5978367202c7def538a))
- Submitters for unreal, katana, vred, keyshot, silhouette, fusion and modo ([#186](https://github.com/uberware/sqi/issues/186)) ([00c14be](https://github.com/uberware/sqi/commit/00c14be967d88df369cc25a189247209a58c231e))
- Unreal shot and fusion saver presets, katana 8 in-process submit and stricter step validation ([#187](https://github.com/uberware/sqi/issues/187)) ([c39cd3d](https://github.com/uberware/sqi/commit/c39cd3d2c72d811f4c348a633be6aba77d758246))
- **presets:** P6 pipeline utility presets ([#190](https://github.com/uberware/sqi/issues/190)) ([218a815](https://github.com/uberware/sqi/commit/218a8150bb9e837791ffa1407234f3a07a9e6192))
- External and clustered NATS deployment mode ([#191](https://github.com/uberware/sqi/issues/191)) ([94bb7c8](https://github.com/uberware/sqi/commit/94bb7c863b4b15eb5af0dba2b14a82d13f8d9a3a))
- Scheduler high availability ([#193](https://github.com/uberware/sqi/issues/193)) ([605977e](https://github.com/uberware/sqi/commit/605977e0b5606bee02d931ca9128ee536ec11c9e))
- Load and soak harness (sqi-load) ([#194](https://github.com/uberware/sqi/issues/194)) ([018460f](https://github.com/uberware/sqi/commit/018460ff7f9587e96f40542c0d5df218acd14cea))
- Task progress, status text and job progress_percent ([#199](https://github.com/uberware/sqi/issues/199)) ([5e9cce4](https://github.com/uberware/sqi/commit/5e9cce46264725b5d5d268689a1bbdc539afb7b7))
- Report remaining time and ETA for jobs and queues ([#202](https://github.com/uberware/sqi/issues/202)) ([8ae898a](https://github.com/uberware/sqi/commit/8ae898a4ef51236ed2fbc9befbdf850907b5a18b))
- Report task progress and status from shipped presets ([#203](https://github.com/uberware/sqi/issues/203)) ([dc210fc](https://github.com/uberware/sqi/commit/dc210fce1c2c55b783f6bdd1436c724e16a0f1fb))
- Capacity groups ([#204](https://github.com/uberware/sqi/issues/204)) ([a0c18a8](https://github.com/uberware/sqi/commit/a0c18a8d7028226bae1468e8fb3e1b5d8228c585))
- Acting capacity providers (wake-on-LAN and script) ([#208](https://github.com/uberware/sqi/issues/208)) ([5c4545f](https://github.com/uberware/sqi/commit/5c4545f90962f727f23c64623fb79d04a5013cf4))
- Run Unreal, Houdini and Blender on macOS workers ([#212](https://github.com/uberware/sqi/issues/212)) ([0f1f3b4](https://github.com/uberware/sqi/commit/0f1f3b4d843d61487be244993e457ccef46cdd6a))
- **web:** Bulk pause and resume on the job list, and keep every bulk action failure ([#221](https://github.com/uberware/sqi/issues/221)) ([5f3efdb](https://github.com/uberware/sqi/commit/5f3efdbb0c31bf6cee7b17eb1d3c687af7fd3900))
- **web:** Pause and resume on the job list, and job actions on the job detail page ([#224](https://github.com/uberware/sqi/issues/224)) ([ba9f053](https://github.com/uberware/sqi/commit/ba9f0538318236cd52794aeffe48fe8fc6ebd7bf))
- Catch up with upstream OpenJD spec and pin the reference to openjd-model 0.14.0 ([#227](https://github.com/uberware/sqi/issues/227)) ([e8c0a75](https://github.com/uberware/sqi/commit/e8c0a75174c9c20cfe631f278c4c2d7eba12575f))
- Submit jobs paused, combining with depends_on ([#239](https://github.com/uberware/sqi/issues/239)) ([67a269c](https://github.com/uberware/sqi/commit/67a269c4b6638e2795fcccf4a239ac765f93e3a4))
- Beta install path for systemd, launchd and Windows services ([#241](https://github.com/uberware/sqi/issues/241)) ([e7d32ac](https://github.com/uberware/sqi/commit/e7d32ac4789f5dd390223000ac1ab2e5ff32ea95))


### Refactoring

- **store:** Delete unused store methods and seed tests through production writes ([#161](https://github.com/uberware/sqi/issues/161)) ([08644bf](https://github.com/uberware/sqi/commit/08644bf0299f486dfa75c95f7ccb0b7cfa28019b))
- **store:** Prepare the store for a second SQL dialect ([#165](https://github.com/uberware/sqi/issues/165)) ([15a288a](https://github.com/uberware/sqi/commit/15a288a46f4c9e88526581a68310153a80b99cc3))


### Testing

- Report where a test server's startup stalls ([#171](https://github.com/uberware/sqi/issues/171)) ([0c00ff8](https://github.com/uberware/sqi/commit/0c00ff85c718e57d1f47921a4e45a24f6a364570))
- Allow 60s for the test server to start ([#178](https://github.com/uberware/sqi/issues/178)) ([d056379](https://github.com/uberware/sqi/commit/d056379ddc3e035122265523f407b0fd8e1be8f8))
- **chaos:** Chaos testing suite on the load harness (H13a) ([#213](https://github.com/uberware/sqi/issues/213)) ([dbf956f](https://github.com/uberware/sqi/commit/dbf956f1c65793603128bdcaa524b6e9d94b980d))
- **chaos:** Database, disk, fd-limit, identity and clock-skew faults (H13b) ([#215](https://github.com/uberware/sqi/issues/215)) ([8757bfe](https://github.com/uberware/sqi/commit/8757bfe83304ff2e2af24ef0fc606a948e5b763a))

## [0.3.0] — 2026-08-19


### Bug Fixes

- Duplicate websocket push on subscribe ([#87](https://github.com/uberware/sqi/issues/87)) ([19b0607](https://github.com/uberware/sqi/commit/19b060770ff25a67dc94b2172e4b570a3353e008))
- Enforce task state machine on task status writes ([#97](https://github.com/uberware/sqi/issues/97)) ([9c386d4](https://github.com/uberware/sqi/commit/9c386d42c6f28a6ab9250a53916063fc1242b4c9))
- **web:** Upgrade react-router to 8.3.0 for GHSA-qwww-vcr4-c8h2 ([#101](https://github.com/uberware/sqi/issues/101)) ([09b3ac6](https://github.com/uberware/sqi/commit/09b3ac636b22f0d15674ee557157a9c8bdfef0c6))
- Atomic job submission ([#113](https://github.com/uberware/sqi/issues/113)) ([b1aa609](https://github.com/uberware/sqi/commit/b1aa609273526d11c92cd516934fbb6b6cf7b3fc))
- **scheduler:** Match attr.worker.os.family macos against a darwin worker ([#116](https://github.com/uberware/sqi/issues/116)) ([cdf0815](https://github.com/uberware/sqi/commit/cdf0815ef964a250d426d170855e566ba64f4f0a))
- **scheduler:** Resolve attr.worker.cpu.arch against a worker-reporte… ([#117](https://github.com/uberware/sqi/issues/117)) ([874c85f](https://github.com/uberware/sqi/commit/874c85fa29e22afd89a3eb447e1c18f97bc5aea3))


### Documentation

- Correct project status and documentation drift ([#98](https://github.com/uberware/sqi/issues/98)) ([9026e68](https://github.com/uberware/sqi/commit/9026e68cba99bbb3cad386440c642d3b22e463af))
- Update documentation and product descriptions and readme data ([#122](https://github.com/uberware/sqi/issues/122)) ([edb436b](https://github.com/uberware/sqi/commit/edb436bbca28266a156db437d691a97e4728fd3f))


### Features

- Authentication infrastructure ([#80](https://github.com/uberware/sqi/issues/80)) ([15e72b6](https://github.com/uberware/sqi/commit/15e72b66037dca9c38fe108eeb91fe499d1bf7ae))
- Local accounts, login sessions, auth shell ([#81](https://github.com/uberware/sqi/issues/81)) ([a55e203](https://github.com/uberware/sqi/commit/a55e203cb3852c4f849d918853cc2bfb45b258e1))
- Api keys ([#82](https://github.com/uberware/sqi/issues/82)) ([7dcb0e0](https://github.com/uberware/sqi/commit/7dcb0e0dc49c043c517e09c81b699084f529aa7e))
- Role-based access control ([#83](https://github.com/uberware/sqi/issues/83)) ([3190510](https://github.com/uberware/sqi/commit/3190510f14c6055d5759ed33dd2de7b5f5058918))
- Job owner binding ([#84](https://github.com/uberware/sqi/issues/84)) ([8d7cf58](https://github.com/uberware/sqi/commit/8d7cf58c5c2b603eb31e2d9b6b4afb1b7167b387))
- Auth admin and testing ([#85](https://github.com/uberware/sqi/issues/85)) ([e1003da](https://github.com/uberware/sqi/commit/e1003daa5cdaf98acd8c4db12b1400894e1b52f4))
- LDAP and AD integration ([#86](https://github.com/uberware/sqi/issues/86)) ([4339e31](https://github.com/uberware/sqi/commit/4339e31bd086d0fcd3451dc38917b00662b5dc19))
- OIDC compatible SSO and standardization with LDAP support ([#95](https://github.com/uberware/sqi/issues/95)) ([842e198](https://github.com/uberware/sqi/commit/842e198031515da35df286bb5c7e4f860394a977))
- Task isolation run as user ([#99](https://github.com/uberware/sqi/issues/99)) ([785034d](https://github.com/uberware/sqi/commit/785034d7ece38ef23398f88cc05796c91c1cc839))
- Improved openJD conformance ([#100](https://github.com/uberware/sqi/issues/100)) ([2cdef4f](https://github.com/uberware/sqi/commit/2cdef4f78618cfdabad999d7559180c4a31ba585))
- Support the OpenJD EXPR extension ([#114](https://github.com/uberware/sqi/issues/114)) ([0682598](https://github.com/uberware/sqi/commit/068259857ae4c3557f47ebade8b17da11b33f402))
- Ffmpeg presets ([#115](https://github.com/uberware/sqi/issues/115)) ([91bb943](https://github.com/uberware/sqi/commit/91bb943281a5cc04c78220fc91819330e2eec364))
- Mistika render presets ([#118](https://github.com/uberware/sqi/issues/118)) ([fe14c99](https://github.com/uberware/sqi/commit/fe14c99ead5acc63e93bb29b9e59f20b19ba7b99))
- Product readme markdown documentation ([#121](https://github.com/uberware/sqi/issues/121)) ([f434293](https://github.com/uberware/sqi/commit/f434293660dc417aad60022df8d86ae1f77383f3))

## [0.2.0] — 2026-07-13


### Documentation

- Usage pools are product limits ([5f308b7](https://github.com/uberware/sqi/commit/5f308b7a417b68ae0f0056dec4f92cab071fbea8))
- Integrate MkDocs site with GitHub Pages deployment on release ([#65](https://github.com/uberware/sqi/issues/65)) ([34d41ce](https://github.com/uberware/sqi/commit/34d41cec3aeec0fdfdcc3fdb8affb5ebce6fe185))
- Update to version 0.2.0 ([#69](https://github.com/uberware/sqi/issues/69)) ([8da5a79](https://github.com/uberware/sqi/commit/8da5a796e6abbc434fa8a1de220d8a4f9d2b1d70))


### Features

- Openjd extension infrastructure ([#47](https://github.com/uberware/sqi/issues/47)) ([9df4536](https://github.com/uberware/sqi/commit/9df4536c18a5faff7b5a7554c6d7181c83bccfad))
- Product definition system ([#48](https://github.com/uberware/sqi/issues/48)) ([3dd93cf](https://github.com/uberware/sqi/commit/3dd93cf91320b3650dfa73d15f67d325e8b80686))
- Compute location entity and affinity ([#49](https://github.com/uberware/sqi/issues/49)) ([d7c0435](https://github.com/uberware/sqi/commit/d7c043583b3700fde31045a6b6b993108622d0b3))
- Product management UI ([#50](https://github.com/uberware/sqi/issues/50)) ([91dc3ba](https://github.com/uberware/sqi/commit/91dc3ba6234235ef207b4fec7e44981e0fc8ef1c))
- Product driven submission form ([#51](https://github.com/uberware/sqi/issues/51)) ([1796efb](https://github.com/uberware/sqi/commit/1796efbba754e0b7ff2d0edbb3b178ccc97798d5))
- Additional path translation modes ([#54](https://github.com/uberware/sqi/issues/54)) ([a6af224](https://github.com/uberware/sqi/commit/a6af22452feb6b15e7d9045952db5eac34d71bca))
- S3 storage support ([#56](https://github.com/uberware/sqi/issues/56)) ([e2824fa](https://github.com/uberware/sqi/commit/e2824fa7669d1045591aa087c4ed3864af76c563))
- Preset library integration ([#59](https://github.com/uberware/sqi/issues/59)) ([a7ca63c](https://github.com/uberware/sqi/commit/a7ca63ce20032e697074259139e83a43103908ac))
- List filters ([#60](https://github.com/uberware/sqi/issues/60)) ([5cfb876](https://github.com/uberware/sqi/commit/5cfb876cb09311451fbd3eee62c69aa94947072e))
- Dcc submitter framework ([#64](https://github.com/uberware/sqi/issues/64)) ([f216d08](https://github.com/uberware/sqi/commit/f216d086567fae3f00022b11dedcd68cf7f0a4e9))
- Auto detect worker capabilities ([#70](https://github.com/uberware/sqi/issues/70)) ([d2bfb2c](https://github.com/uberware/sqi/commit/d2bfb2c2fa29732bc5b4725c9563ceba97f3ddd5))
- Unschedulable ux ([#71](https://github.com/uberware/sqi/issues/71)) ([641b752](https://github.com/uberware/sqi/commit/641b7522d9ef25f5fe2836da77a847b4ff3c0768))
- Sqi chunk bounds ([#74](https://github.com/uberware/sqi/issues/74)) ([45b35c9](https://github.com/uberware/sqi/commit/45b35c9d6f1ba2b8acbb00a9b5c9db56edd8f341))
- Test job presets ([#75](https://github.com/uberware/sqi/issues/75)) ([c575315](https://github.com/uberware/sqi/commit/c575315cfbaaee742bbb5f9ea27ddbe0cbe84fe4))
- Auto retry failure limits ([#76](https://github.com/uberware/sqi/issues/76)) ([2e12fed](https://github.com/uberware/sqi/commit/2e12fed672bf20ec31a3c124720ce75695b8ad7c))
- Cross job dependencies ([#77](https://github.com/uberware/sqi/issues/77)) ([3ad1af8](https://github.com/uberware/sqi/commit/3ad1af83c55e7d3a7700d809cf0a1f80fbd3fb39))


### Refactoring

- Preset namespace sqi ([#73](https://github.com/uberware/sqi/issues/73)) ([3dae608](https://github.com/uberware/sqi/commit/3dae60875c921aaeebe4da90eb7317589384dd3c))


### Testing

- **integration:** Stage_locally end-to-end with a real worker binary ([#55](https://github.com/uberware/sqi/issues/55)) ([5daa9b5](https://github.com/uberware/sqi/commit/5daa9b57c29b9c9be021c085340b64020acc34b0))

## [0.1.0] — 2026-06-25


### Bug Fixes

- **lint:** Remove cyclop skip-tests option unsupported in golangci-lint v2 ([65cd7b3](https://github.com/uberware/sqi/commit/65cd7b330ec5231668d643ad4a03d101ab9aa12a))
- **lint:** Resolve golangci-lint errors ([204c0de](https://github.com/uberware/sqi/commit/204c0decbb1f14a7682a4c04febf7dc3941c8c0c))
- **test:** Darwin requires unix for memsize ([dea9175](https://github.com/uberware/sqi/commit/dea9175e9bdf195d94620480fa80bdb91c6845b7))
- Missed a file in the last commit ([ef43c78](https://github.com/uberware/sqi/commit/ef43c78f9c318940090c4573563b027653e4fd14))
- Raw string instead of identifier in test ([02d4721](https://github.com/uberware/sqi/commit/02d4721d7e42532ec6d965071ee691cc27d40f6e))
- Multiple farm queries ([91bdc02](https://github.com/uberware/sqi/commit/91bdc026022d30e055d33ce32718ee30427b4733))
- WorkQueue streams enforce DeliverAll ([778e2a2](https://github.com/uberware/sqi/commit/778e2a250bcf85bfdb9bee3c8b6800403bee163f))
- Possible race condition in cancelJob ([4371509](https://github.com/uberware/sqi/commit/437150930cedd1f4abc00c8a5209764b549890a8))
- Non-atomic patchJob ([54d77bd](https://github.com/uberware/sqi/commit/54d77bda3b7bc7a9bb18823f79ad5e96b99f93d8))
- **scheduler:** Propagate lifecycle context to NATS handlers; guard step completion ([9349abc](https://github.com/uberware/sqi/commit/9349abc39a0d96f5e01bc9abfc2efe662d42a3d8))
- **ws:** Send subscribe ack before replaying buffered events ([d5242aa](https://github.com/uberware/sqi/commit/d5242aa9713fffae2f702e29c1d3d8cb691ef5a9))
- Race condition on channel close ([845635e](https://github.com/uberware/sqi/commit/845635e6da7e9de715d03ef7fe5ad454bda1b6a2))
- Workers without a farm affiliation are valid ([5a70858](https://github.com/uberware/sqi/commit/5a708584ac214625b2e4d10c723374c4fbb06afc))
- Updated docker build ([4c03692](https://github.com/uberware/sqi/commit/4c03692dd7d1919920e2bfe38511d5db12ba52ee))
- Updated wasi-threads package to pass CI ([9cc12a6](https://github.com/uberware/sqi/commit/9cc12a6abd345949f8ce78103433c5f11c2bcc55))
- Locked napi versions for CI ([69f1072](https://github.com/uberware/sqi/commit/69f1072933a1226919280d755be5674f1c12014a))
- MacOS instructions use correct reverse-DNS for uberware.net ([b320476](https://github.com/uberware/sqi/commit/b320476ffa3539c20c6c83b3c0ca049faabe4971))
- NATS listens on all interfaces by default ([6a9f7d4](https://github.com/uberware/sqi/commit/6a9f7d49c2d3ade5d00d6011d8a1cd1ed26b6521))
- Inconsistency in rate limiting ([77fbfc0](https://github.com/uberware/sqi/commit/77fbfc0c12049d9b6e13369750082269a7ad0237))
- Separate build cache scopes for GHCR publish action ([4bfd50e](https://github.com/uberware/sqi/commit/4bfd50e0ab73698b2c990ca01627a044d2b980b3))
- Python 3.9 mypy ci validation ([a464d07](https://github.com/uberware/sqi/commit/a464d073145eb65ab48724a63d13b41d012ae636))
- **ui:** Serve SPA shell for root-based deep links instead of 404 ([12ddf0a](https://github.com/uberware/sqi/commit/12ddf0a521b35eca120c9567f50eff30362ccb85))
- Dropped message issues ([569a8ac](https://github.com/uberware/sqi/commit/569a8ac5c0a944d7e08837e8007e9c79298eb3b5))
- Formatting failure ([42ebc8f](https://github.com/uberware/sqi/commit/42ebc8f1e833ce37f6b614999b4ebd37be9b0062))
- Propagate failure anc cancel state across dependency steps ([29a9db5](https://github.com/uberware/sqi/commit/29a9db529d09582e5fd5e81be1ee8b8eaecc3324))
- Remove uv.lock accidentally added that broke dependabot ([b9c02b2](https://github.com/uberware/sqi/commit/b9c02b21dc098233e056fa6423515bf37047c1b9))
- Ignore dependabot issue with python 3.9 ([4cc641e](https://github.com/uberware/sqi/commit/4cc641e5459156bee8c6db90afdd026845963e81))
- Worker name ([17113d5](https://github.com/uberware/sqi/commit/17113d5ef6c5ccab9ff7506e4896182222eeb398))
- Ci lint ([1903dde](https://github.com/uberware/sqi/commit/1903dde77df25674b0f4511969c8b2190d21d659))
- Worker failed to resolve relative path ([0591a10](https://github.com/uberware/sqi/commit/0591a10308b24e6ba2503ec10dd071e1c949241e))
- Job steps and tasks did not scroll ([0e3e48d](https://github.com/uberware/sqi/commit/0e3e48db1fed1d3bf481b654aed855608b3476b8))
- Job timing and task cleanup ([f4ac54f](https://github.com/uberware/sqi/commit/f4ac54f5db1e99e45fa88d95100be7dd9bc71eba))
- **openjd:** Missing vcpu min compliance ([#26](https://github.com/uberware/sqi/issues/26)) ([21f59d6](https://github.com/uberware/sqi/commit/21f59d604f7af7db6ca1137705397d2df0d3c9de))
- **bus:** Flush lease subscription to avoid request/reply race ([720df16](https://github.com/uberware/sqi/commit/720df166108372cc2b5f398076ecb6ef35c26335))


### Build

- Makefile, golangci-lint, formatting hooks ([2057822](https://github.com/uberware/sqi/commit/20578225c405598c4554dcecbdd0e32d074d3c70))
- **web:** Eslint, prettier, strict typescript, vitest, ci integration ([54892f4](https://github.com/uberware/sqi/commit/54892f493a8036c28c9ec3f03fec607847c9e0e7))
- **web:** Wire npm build into makefile and goreleaser ([3598dc0](https://github.com/uberware/sqi/commit/3598dc031f58316df53c535256691977499ac766))


### CI

- Github actions, dependabot, security policy ([d1c8adf](https://github.com/uberware/sqi/commit/d1c8adf190c11fe3fc43778a54de7018a31f0f3a))
- Race detector and coverage gate ([746a50a](https://github.com/uberware/sqi/commit/746a50a41955aa1da3bab4b1a79f61f3d865f447))
- **client/py:** Lint/type/test matrix, integration job, and release wheel packaging ([2a95025](https://github.com/uberware/sqi/commit/2a95025b8bcdee6ac15146daeeeba9ac435fd978))
- Fix shellcheck SC2155 in cross-platform-runtime smoke step ([b3559be](https://github.com/uberware/sqi/commit/b3559becf52b177f3830f18d519640ecd84b6633))
- Extract rcodesign with --wildcards so GNU tar finds it on linux ([#43](https://github.com/uberware/sqi/issues/43)) ([0cadeff](https://github.com/uberware/sqi/commit/0cadeff44f90816c5a0bdd81ff99c39939b6acf1))
- Prevent goreleaser dirty-state abort from changelog and rcodesign tarball ([#44](https://github.com/uberware/sqi/issues/44)) ([82df3a9](https://github.com/uberware/sqi/commit/82df3a9de737349ecc46ccd2997be33bdf1d7d20))
- Zip darwin binaries before notarizing (apple rejects bare mach-o) ([#45](https://github.com/uberware/sqi/issues/45)) ([be964c1](https://github.com/uberware/sqi/commit/be964c17952ee81d2af369f6b67c6cd4f032ade2))
- Raise rcodesign notarization wait limit to 30 minutes ([#46](https://github.com/uberware/sqi/issues/46)) ([ae370c5](https://github.com/uberware/sqi/commit/ae370c5165eb70358e20d3b0be5f761de3a6ccba))


### Documentation

- Initial documentation ([773609a](https://github.com/uberware/sqi/commit/773609a289cc8986ddeb0bcf24f7c6d1fa0d49e4))
- **worker:** Readme, deployment, configuration, capabilities, docker, godoc, dev guide ([84a8d9c](https://github.com/uberware/sqi/commit/84a8d9c0e5eaaf41611e2c10506571b92200630f))
- **web:** Readme, dev guide, build docs, jsdoc, accessibility baseline ([2c44678](https://github.com/uberware/sqi/commit/2c446787151f09b87891bfbc4f6c2d0328edd5d0))
- **client/py:** Readme, reference doc, examples, docstrings, and dev guide ([e34d0dc](https://github.com/uberware/sqi/commit/e34d0dc2a0ca7bcc80ce3cf17802e021b965c0ef))
- Add cross-platform validation guide ([ff5f69e](https://github.com/uberware/sqi/commit/ff5f69ef72a4e3bb599bac1e6ce23c9aae2aebac))


### Features

- **cli:** Cobra scaffold with serve/version/migrate/config subcommands ([ffa1ad1](https://github.com/uberware/sqi/commit/ffa1ad1a7cb7a091e2ed095bb80797a6ed9cea7b))
- **config:** Layered config loading with example file ([596920a](https://github.com/uberware/sqi/commit/596920a2e9dcc1fc1bec3eb8b29811e7bf189ed5))
- **log:** Slog-based structured logging and request middleware ([0f34f1a](https://github.com/uberware/sqi/commit/0f34f1abdf623f7569788fa806edfae9513e455f))
- **obs:** Prometheus metrics, health endpoints, pprof ([f69b2da](https://github.com/uberware/sqi/commit/f69b2da37a89028dd4800fc6dfb1d772e6483a43))
- **store:** Sqlite driver, schema, migrations ([51c83b6](https://github.com/uberware/sqi/commit/51c83b667b8515730abbed0e6ac4a1df3f50a6b0))
- **store:** Repository interface and sqlite implementation ([96d9bf6](https://github.com/uberware/sqi/commit/96d9bf6859111788783a01ab2a38cf07493c607f))
- **store:** Backup utility and in-memory fake ([b762a78](https://github.com/uberware/sqi/commit/b762a78fa58334078df25d0a16d26f2c1eb49166))
- **bus:** Embed nats jetstream with streams and subjects ([62f8783](https://github.com/uberware/sqi/commit/62f87838c5fd44cad6f2e937313bf898470bcce6))
- **bus:** Typed client, consumers, reconnect, graceful shutdown ([c9aff40](https://github.com/uberware/sqi/commit/c9aff4003f0484540d5d5b7b8d982d6f7dbe77c4))
- **openjd:** Parser, validator, parameter-space expansion ([e07f8ea](https://github.com/uberware/sqi/commit/e07f8eaf418f5bd7f5ba3d7aed1705748f118bc8))
- **openjd:** Persistence, task state machine, dependency resolution ([b4d610f](https://github.com/uberware/sqi/commit/b4d610fd44a96c7e2a8969098fecf0b2c1566397))
- **scheduler:** Assignment loop and worker registry with heartbeats ([97dce0f](https://github.com/uberware/sqi/commit/97dce0ff62366c6e6623e38aa188baefadd3005d))
- **scheduler:** Task selection, matching, policy, license gating ([9edbdbc](https://github.com/uberware/sqi/commit/9edbdbc21cb11b48b34bdead7559e9756c865aff))
- **scheduler:** Attempts, cancellation, instrumentation ([d3a50bb](https://github.com/uberware/sqi/commit/d3a50bb09b116dead9f9953b886d3a9014988f91))
- **worker-protocol:** Wire protocol and server-side handlers ([750ff46](https://github.com/uberware/sqi/commit/750ff46b3d008999f112adab15a890bb84529f06))
- **worker/cli:** Worker entry point with start/version/config subcommands ([37605fc](https://github.com/uberware/sqi/commit/37605fc991176454c61a4d01c658880e9541377e))
- **storage:** Named locations and resolved-mode path translation ([bc28836](https://github.com/uberware/sqi/commit/bc2883687b3e83373cea46503f8c0b6a085f7aea))
- **worker/config:** Typed config struct, worker id persistence, layered loading, and validation ([6e8e885](https://github.com/uberware/sqi/commit/6e8e885fbe926bd4e15e88993555bdf53f7af124))
- **worker/capabilities:** Auto-detection, manual tag overrides, and tests ([1b753c3](https://github.com/uberware/sqi/commit/1b753c3d801bca634a40215f8e3f7d88e7bd8f65))
- **worker/config:** Example yaml, dry-run flag, and config loader tests ([5d46a5c](https://github.com/uberware/sqi/commit/5d46a5c34df88cbb42c3da2a4365db5337f9c4fe))
- **worker/obs:** Slog, health endpoints, prometheus metrics, pprof ([30726b1](https://github.com/uberware/sqi/commit/30726b1fe0a80b709cfa258ebeda9cdc2c6ba6ba))
- **worker/nats:** Remote nats client with reconnect and tls ([2acd61e](https://github.com/uberware/sqi/commit/2acd61e967cc00a6dc5cced43b991b551d0e3b64))
- **worker/nats:** Remote nats client lifecycle with graceful drain ([3ba266d](https://github.com/uberware/sqi/commit/3ba266d32086d46f1ae9a92e0200094f7826dd7e))
- **licenses:** Pool crud, checkout records, admission check ([7faa7de](https://github.com/uberware/sqi/commit/7faa7de3ed67d1c24723fa250f1f4f385abfd0ed))
- **api:** Chi router with standard middleware ([938c603](https://github.com/uberware/sqi/commit/938c603b71474a062297db71866dec61dbceb994))
- **api:** Job endpoints (submit, list, detail, patch, cancel) ([e9c7c45](https://github.com/uberware/sqi/commit/e9c7c45d95b92daf09d5db1e5511883cbeb11dd0))
- **api:** Task endpoints (list, detail, logs, retry) ([2261b58](https://github.com/uberware/sqi/commit/2261b58a0697e7a1c2ed9a2ec57a76105c3102d5))
- **api:** Worker endpoints and admin actions ([5b4d5ce](https://github.com/uberware/sqi/commit/5b4d5ce39ead0cc72e9635c8f6b210fb1a41f540))
- **worker/registration:** Register, deregister, re-register on reconnect ([4eaceaa](https://github.com/uberware/sqi/commit/4eaceaa65e4299c01f59e6466ab261dfdf794ecb))
- **api:** Farm, queue, storage-location, license-pool crud ([a5a7f73](https://github.com/uberware/sqi/commit/a5a7f7388587b96933fa60a4cc22150a728400e3))
- **api:** RFC 7807 error format ([2612457](https://github.com/uberware/sqi/commit/261245764215e2730aee16385f0e644fea3b97f6))
- **api:** Openapi spec ([650676a](https://github.com/uberware/sqi/commit/650676a2ddc067e6628bb7fe54b217cb83c5ab0a))
- **api:** Versioning headers ([751902d](https://github.com/uberware/sqi/commit/751902db2c354dba795ebd54a28d272ffbe8935c))
- **ws:** Upgrade handler and message envelope ([509c1a8](https://github.com/uberware/sqi/commit/509c1a8a7217208733286c1ccefedec0c5b2e508))
- **ws:** Subscriptions, nats fanout, lifecycle ([29797db](https://github.com/uberware/sqi/commit/29797dbc8606a0c082ec9424b98358e51bffc517))
- **ui:** Embedded static asset hosting with placeholder ([06e6b4f](https://github.com/uberware/sqi/commit/06e6b4f23df0a26d14f995065742160f74464e74))
- **discovery:** Mdns broadcast for the server ([ef31dd9](https://github.com/uberware/sqi/commit/ef31dd946eb787b3326230c77035e34f25b80d26))
- **store:** Add Statuses IN-filter to ListTasksOptions ([7e560c6](https://github.com/uberware/sqi/commit/7e560c620a1c2ad14359b21d5afb3f2531295b33))
- **api:** Add per-IP token-bucket rate limiting (20 req/s, burst 40) ([fd386ec](https://github.com/uberware/sqi/commit/fd386ec3455ab6002e9e99a5a94f133c054d2fa6))
- **worker/heartbeat:** Periodic heartbeat with status payload and reconnect watchdog ([0d1afd5](https://github.com/uberware/sqi/commit/0d1afd5a9f9c54be4e097fdb37cbebc14c7e61a5))
- **worker/discovery:** Mdns server discovery with explicit address fallback ([fe6e3d3](https://github.com/uberware/sqi/commit/fe6e3d315505a457815338e2fb7a275e6edb6464))
- **worker/pull:** Work assignment pull loop with ack/nack semantics ([7e5c51d](https://github.com/uberware/sqi/commit/7e5c51d3bee1460b731f2a4df5d20eda51eabda6))
- **worker/session:** Session lifecycle with working directory and environment setup/teardown ([006a37d](https://github.com/uberware/sqi/commit/006a37d9565813ae4a490eaac1d8892d2773914a))
- **worker/executor:** Bare-metal process executor with env, cwd, capture, timeout, concurrency, and tests ([a55c2ca](https://github.com/uberware/sqi/commit/a55c2cae035d1f89b1c5196f251f6c63032a124b))
- **worker/paths:** Resolved-mode path substitution, openjd path mapping file, and tests ([ec5eb41](https://github.com/uberware/sqi/commit/ec5eb411c945d0df00623ccf246be682ecee5d79))
- **worker/logs:** Log streaming to nats with sequence numbers, chunking, flush-on-exit, and tests ([3d9bb92](https://github.com/uberware/sqi/commit/3d9bb92c5a3aebee46969f953217a16ccc3533bc))
- **worker/openjd:** Openjd progress, status, and fail line interception with tests ([3b9a659](https://github.com/uberware/sqi/commit/3b9a65916f31de41a8c7c9367f2306068b608c2e))
- **worker/status:** Task status publisher with progress, session id, and shutdown flush ([f16b543](https://github.com/uberware/sqi/commit/f16b5434724f2582b8e039c710a786456a3de555))
- **worker/cancel:** Task cancellation with sigterm/sigkill grace period, windows support, and tests ([4066bec](https://github.com/uberware/sqi/commit/4066bec6dfee05dae54dd97a6cd3fe3e80b21c1a))
- **worker/shutdown:** Graceful shutdown with in-flight task drain and force-kill fallback ([b025bc6](https://github.com/uberware/sqi/commit/b025bc6e968e56064189f75978c39f4d461de0ff))
- **web:** Vite react-ts bootstrap with dev proxy and embed integration ([a500ff9](https://github.com/uberware/sqi/commit/a500ff92c52372a63aa8854eb9d22f06cf3c6234))
- **web:** Design tokens, global styles, app shell, nav, error boundary ([8feee09](https://github.com/uberware/sqi/commit/8feee09046fd18f915dbda478eec46014f26c935))
- **web/api:** Typed fetch client, domain types, tanstack query, list and mutation hooks ([050d195](https://github.com/uberware/sqi/commit/050d1956eb05ac69daafbdb76b8d8becc0a398b7))
- **web/ws:** Websocket client with reconnect, typed dispatch, react context, status badge ([0e842f6](https://github.com/uberware/sqi/commit/0e842f6976dbe5ac8362dceacf85e760c108917f))
- **web/routing:** React router, notfound page, active nav, url-driven job filter state ([c1fcb9b](https://github.com/uberware/sqi/commit/c1fcb9b8dd257af88aaf826ae6474d8d568bbb80))
- **web/jobs:** Job list with status filter, search, sort, per-row cancel, bulk cancel ([8f936f2](https://github.com/uberware/sqi/commit/8f936f276fbfad0b1b13c13ebd1844ae3f624cb7))
- **web/jobs:** Job detail with metadata, step breakdown, task table, retry, log link ([1fc00ba](https://github.com/uberware/sqi/commit/1fc00bae61dad06adea1bc138699da758529f1a3))
- **web/logs:** Log viewer with pagination, live tail, ansi color, line numbers, copy ([1c8f14b](https://github.com/uberware/sqi/commit/1c8f14baa90847baf3c7ff6ff7e5221b5f68fba3))
- **web/realtime:** Websocket-driven job list and detail updates, refresh fallback ([7f6a506](https://github.com/uberware/sqi/commit/7f6a506b8deed86bf37b487deff89b2bce20f5af))
- **web/submit:** Openjd submission form with queue selector, codemirror, validation errors, redirect ([1d0a486](https://github.com/uberware/sqi/commit/1d0a486192822012612f20cb7e6e0346bf383cc9))
- **web/workers:** Worker list with status filter, enable/disable, live updates, tag display ([53a2ad6](https://github.com/uberware/sqi/commit/53a2ad647113c857e87a8cbb541c2f5395a4b1c8))
- **web/workers:** Worker detail with capabilities, assigned tasks, enable/disable ([629ab5e](https://github.com/uberware/sqi/commit/629ab5e21610ccee6afde1cf66ccb8d5d757f218))
- **web/dashboard:** Farm summary cards, recent failures, live websocket updates ([7bbeb02](https://github.com/uberware/sqi/commit/7bbeb02c15afdb3adea7915bbfd28e218691b8cc))
- **web/ui:** Datatable, pagination, toast, copy button, relative time components ([f90db9f](https://github.com/uberware/sqi/commit/f90db9f43f3f18d6c589610fc1ab4525ff2ca9a7))
- Add farm and queue management UI with default seed on first startup ([bee009f](https://github.com/uberware/sqi/commit/bee009f6ca61bca665e5c3531063de8456def41b))
- Empty worker farm id will take on work from any farm ([312ee19](https://github.com/uberware/sqi/commit/312ee194d3a08c5ca6562e0e81bfd2f9c015a137))
- **client/py:** Project scaffolding with pyproject, ruff, mypy, pytest, and make targets ([4f9479e](https://github.com/uberware/sqi/commit/4f9479ed4faad880fad15a3b28fb9f9c66216c3f))
- **client/py:** Transport core with typed errors, retries, pagination, and health probes ([3679a00](https://github.com/uberware/sqi/commit/3679a00aafb3fb19f41dbb77cf80a4ed361e577b))
- **client/py:** Typed dataclass models with tolerant parsing and wire fixtures ([4d4db51](https://github.com/uberware/sqi/commit/4d4db516789272c3f4310aef2a2476bcc35e83e8))
- **client/py:** Raw openjd job submission with yaml/json/dict/path inputs ([6847948](https://github.com/uberware/sqi/commit/684794850f4fae242ed552e10436f373427c9611))
- **client/py:** Job listing, detail, pause/resume, priority, and cancel ([b5ad9d5](https://github.com/uberware/sqi/commit/b5ad9d5a4d0136b9ba7453af8b093328194c88d4))
- **client/py:** Task queries, retry, and cursor-based log tailing ([e535654](https://github.com/uberware/sqi/commit/e535654578f54c4aadbb755ba62ccfaf05f184db))
- **client/py:** Worker listing, detail, and enable/disable ([4156414](https://github.com/uberware/sqi/commit/4156414b9ac85228a7e0d0226f902115e9e50463))
- **client/py:** Farm, queue, storage-location, and license-pool crud ([2d6b16a](https://github.com/uberware/sqi/commit/2d6b16ade95e3d9dcc3c8d2dc4e3834d8e1f8984))
- **client/py:** Optional websocket event stream and live log tailing ([3dc47e4](https://github.com/uberware/sqi/commit/3dc47e445fea22767d4f7172c706312da54445df))
- **client/py:** Wait_for_job, submit_and_wait, and curated public api ([1395963](https://github.com/uberware/sqi/commit/13959639073cd111f87870d016ad18314e89c2cf))
- Style and cleanup ([5bc01e6](https://github.com/uberware/sqi/commit/5bc01e642d65df35449a5102b2e8cadf990b37c0))
- Usage pool tracking (renamed from license pools) ([f343552](https://github.com/uberware/sqi/commit/f343552c530928c2e174cc25cf2ab3a9f910be13))
- Usage pool tracking (renamed from license pools) ([#20](https://github.com/uberware/sqi/issues/20)) ([10416a5](https://github.com/uberware/sqi/commit/10416a52ba95b70e06540dc42fea91b306d00a3d))
- Named storage locations and resolved path translation ([45852cf](https://github.com/uberware/sqi/commit/45852cf48b419a5c3ecc0290cea4385893873239))
- Dark mode, style improvements, ui fixes ([6f9892c](https://github.com/uberware/sqi/commit/6f9892c5251b6d474d42561983a139969c1c96f3))
- Necessary openJD spec compliance ([eb49e7d](https://github.com/uberware/sqi/commit/eb49e7d24fa2261e5c59bfd00782f4a7085beeec))
- Diagnostic logs observability ([7b044fb](https://github.com/uberware/sqi/commit/7b044fb2249249aa94e2149d175542d1f61dedd1))
- Cpu scheduling ([#22](https://github.com/uberware/sqi/issues/22)) ([37152d1](https://github.com/uberware/sqi/commit/37152d10aa554c412ee3f1de67a388f9b12d80db))
- **openjd:** Spec compliant host requirements ([#25](https://github.com/uberware/sqi/issues/25)) ([78154c2](https://github.com/uberware/sqi/commit/78154c26d20c80cd2a0ca2ce55fd647377e2f518))
- Worker cleanup ([235ee44](https://github.com/uberware/sqi/commit/235ee442bf127dc9978f1e8cc51ef6db3e1f4235))
- Job cleanup ([#28](https://github.com/uberware/sqi/issues/28)) ([194183b](https://github.com/uberware/sqi/commit/194183bcfaee9ec3f0f51ecdc4e08b68db267c8e))
- Task control ([#29](https://github.com/uberware/sqi/issues/29)) ([522cc80](https://github.com/uberware/sqi/commit/522cc8085d03751510a5a4570210ce3637cf07c4))
- Retry jobs ([#31](https://github.com/uberware/sqi/issues/31)) ([180bed3](https://github.com/uberware/sqi/commit/180bed3f2c6f9c0aea84c0417c03702dde438493))
- List filtering ([#33](https://github.com/uberware/sqi/issues/33)) ([2f52921](https://github.com/uberware/sqi/commit/2f52921b21f49604139368b1c6d46a13bade12cd))
- **py:** Access to server and worker version info ([#41](https://github.com/uberware/sqi/issues/41)) ([7509d31](https://github.com/uberware/sqi/commit/7509d319596b281ccad2f8a6e1f29b25d64a03d0))


### Refactoring

- **openjd:** Replace string-prefix error detection with sentinel type ([fb963f7](https://github.com/uberware/sqi/commit/fb963f7bb394c43a78419d4f9b27bbccbfcc2886))


### Testing

- Unit coverage for config, openjd, store, scheduler ([80fc597](https://github.com/uberware/sqi/commit/80fc5979475f88111e5260b5b5e868ec1903567d))
- Rest handler tests and fuzz targets ([027b336](https://github.com/uberware/sqi/commit/027b336b8c22d1393b9398960a039d2a78807e13))
- Websocket unit tests ([98ed8d3](https://github.com/uberware/sqi/commit/98ed8d37d48b6a4fcf6f892323b076dafc949e1a))
- Integration harness and load benchmark ([6826f99](https://github.com/uberware/sqi/commit/6826f9982b071799ffd0b31f9e5a353c06118769))
- More coverage ([c8f48f8](https://github.com/uberware/sqi/commit/c8f48f8d48dcb831f0c657582bb455700ec78130))
- **client/py:** Integration harness and end-to-end submit/query/manage tests against real binaries ([5a54c9b](https://github.com/uberware/sqi/commit/5a54c9b08bd780fd0d842e85847a5e26c0f90e54))
- Backfill unit coverage for bus, scheduler, worker, cmd, and web components ([8c548e0](https://github.com/uberware/sqi/commit/8c548e031a478f3815f7ae0b0991f4022c759ab4))
- **e2e:** Add playwright suite, smoke script, and cross-platform CI ([3cd6199](https://github.com/uberware/sqi/commit/3cd6199cae200615f137692c0c876768a1369a02))


### Style

- Ui updates ([#23](https://github.com/uberware/sqi/issues/23)) ([0c905dc](https://github.com/uberware/sqi/commit/0c905dc8ea6fe49db9a90f81b1b828cadc75b0c9))
- **web:** Icon buttons ([#30](https://github.com/uberware/sqi/issues/30)) ([9fc6555](https://github.com/uberware/sqi/commit/9fc65554b218ba137b9b96cb36eb915e836f2ca3))
- **web:** More icon buttons ([#32](https://github.com/uberware/sqi/issues/32)) ([f261ae4](https://github.com/uberware/sqi/commit/f261ae40d4701d4b02d6b9d0fe3ab470666dee99))


