# Changelog

## [0.100.0](https://github.com/caelis-labs/caelis/compare/v0.99.0...v0.100.0) (2026-12-28)


### Features

* **sdk:** make WebFetch read technical references reliably ([#488](https://github.com/caelis-labs/caelis/issues/488)) ([4f0d663](https://github.com/caelis-labs/caelis/commit/4f0d66368d55224a1eeba4cf4f0e4fbcc0921b74))


### Bug Fixes

* bump built-in Desktop World to v0.7.6 ([#484](https://github.com/caelis-labs/caelis/issues/484)) ([24755e0](https://github.com/caelis-labs/caelis/commit/24755e0c5ec1383700e681c760c3bc5d4afd5d81))
* **tui:** keep model selection local and show canonical ChatGPT labels ([#486](https://github.com/caelis-labs/caelis/issues/486)) ([6dd5181](https://github.com/caelis-labs/caelis/commit/6dd518122ac53ea4b8d7d2a04469cde635597e55))

## [0.99.0](https://github.com/caelis-labs/caelis/compare/v0.98.1...v0.99.0) (2026-12-25)


### Features

* **config:** persist sparse model profiles and channel working windows ([fef59cd](https://github.com/caelis-labs/caelis/commit/fef59cd35456240da1702f6023b2bbf6ec19c028))
* **models:** unify canonical model catalog and on-demand models.dev sync ([50370f2](https://github.com/caelis-labs/caelis/commit/50370f280a7e3b332536ca426c254c8810eefa3c))


### Bug Fixes

* **models:** gate audio input by declared model capabilities and transport support ([#480](https://github.com/caelis-labs/caelis/issues/480)) ([cc192a8](https://github.com/caelis-labs/caelis/commit/cc192a87825e4cbabd049dd1f80ed96fcd59355f))
* **runtime:** unify background compaction on async_compact ([c6ddf45](https://github.com/caelis-labs/caelis/commit/c6ddf45a0951b6e648ced519abe8913c75028d15))


### Performance Improvements

* **tui:** optimize viewport sync, streaming markdown, and theme background rendering ([#483](https://github.com/caelis-labs/caelis/issues/483)) ([064b391](https://github.com/caelis-labs/caelis/commit/064b391040cf47ade4746090d89d165fe59507e8))

## [0.98.1](https://github.com/caelis-labs/caelis/compare/v0.98.0...v0.98.1) (2026-12-24)


### Bug Fixes

* **acp:** preserve external agent stop reasons through turn and task settlement ([#475](https://github.com/caelis-labs/caelis/issues/475)) ([644c171](https://github.com/caelis-labs/caelis/commit/644c171217971fb2627e0d1880a3827c90f8a89b))
* **guardian:** enrich external ACP and subagent approval context ([#476](https://github.com/caelis-labs/caelis/issues/476)) ([6678156](https://github.com/caelis-labs/caelis/commit/66781567b5a3488de7ffa894c39e749a93e733be))
* **models:** recover ChatGPT sign-in and confirm OAuth success after persistence ([66203fd](https://github.com/caelis-labs/caelis/commit/66203fd575e9226b6d5a978dd6f83ccca27daca1))


### Performance Improvements

* **control:** serve live output from bounded memory and coalesce shell previews ([7f84993](https://github.com/caelis-labs/caelis/commit/7f8499346dd022430f02479191f098e81fa98049))

## [0.98.0](https://github.com/caelis-labs/caelis/compare/v0.97.3...v0.98.0) (2026-12-23)


### ⚠ BREAKING CHANGES

* **models:** replace the direct Codex provider with ChatGPT sign-in ([#468](https://github.com/caelis-labs/caelis/issues/468))

### Features

* **models:** replace the direct Codex provider with ChatGPT sign-in ([#468](https://github.com/caelis-labs/caelis/issues/468)) ([a24f86c](https://github.com/caelis-labs/caelis/commit/a24f86ca8e6abfa90b71b3899692a0e77a27db9a))


### Bug Fixes

* **models:** recover damaged ChatGPT registrations and classify sign-in failures ([#471](https://github.com/caelis-labs/caelis/issues/471)) ([744fb43](https://github.com/caelis-labs/caelis/commit/744fb43331df3b51f6ca3ca2f83dbacab60739da))
* **models:** repair ChatGPT host registration and streamed citations ([#469](https://github.com/caelis-labs/caelis/issues/469)) ([8f40bf6](https://github.com/caelis-labs/caelis/commit/8f40bf602c723e3c35f75e02a90fdff68fde175c))
* **models:** retire ChatGPT grants across disconnect and restart ([#470](https://github.com/caelis-labs/caelis/issues/470)) ([90e51a0](https://github.com/caelis-labs/caelis/commit/90e51a04efb1c6da867d51c8f75af2261d64e3d3))
* **tui:** anchor slash commands to the composer and simplify selection ([#462](https://github.com/caelis-labs/caelis/issues/462)) ([138aacd](https://github.com/caelis-labs/caelis/commit/138aacd61a3673f7c8b0b3e6507582a4eae51ee0))
* **tui:** prevent stalled subagent history and output recovery ([#463](https://github.com/caelis-labs/caelis/issues/463)) ([5681531](https://github.com/caelis-labs/caelis/commit/56815317c529062f437d2036a6ce0fc17b8a9ac7))
* **tui:** simplify slash command and skill suggestions ([#465](https://github.com/caelis-labs/caelis/issues/465)) ([5fb5020](https://github.com/caelis-labs/caelis/commit/5fb5020a9f908e4a5596b146e2c4d075cc2be4ef))
* **tui:** unify composer selectors and centered overlays ([#466](https://github.com/caelis-labs/caelis/issues/466)) ([a573063](https://github.com/caelis-labs/caelis/commit/a5730633cbc487262df589ef228c113bedfc5184))

## [0.97.3](https://github.com/caelis-labs/caelis/compare/v0.97.2...v0.97.3) (2026-12-22)


### Bug Fixes

* **gatewayapp:** skip legacy sessions during model disconnect ([#459](https://github.com/caelis-labs/caelis/issues/459)) ([d687e5a](https://github.com/caelis-labs/caelis/commit/d687e5a812ac9ecf40a9d055e59a364049674f8e))
* **tui:** show local prompts and steers immediately and fold long input ([#461](https://github.com/caelis-labs/caelis/issues/461)) ([466070c](https://github.com/caelis-labs/caelis/commit/466070c2356101b9f965b11a74e79683624cd4ff))

## [0.97.2](https://github.com/caelis-labs/caelis/compare/v0.97.1...v0.97.2) (2026-12-21)


### Bug Fixes

* bound TUI stream and transient retention ([#452](https://github.com/caelis-labs/caelis/issues/452)) ([9040629](https://github.com/caelis-labs/caelis/commit/904062995bf822a60c3a245b7b971b94508ba097))
* bump built-in Desktop World to v0.7.5 ([#451](https://github.com/caelis-labs/caelis/issues/451)) ([e5fca5d](https://github.com/caelis-labs/caelis/commit/e5fca5df3aaa07cca2d0e76cc5cb38ec87f48f0d))
* **codex:** translate persistent reasoning effort on wire ([#450](https://github.com/caelis-labs/caelis/issues/450)) ([0894458](https://github.com/caelis-labs/caelis/commit/08944586d50e2f233244202801140c2c3109a9e5))
* **gatewayapp:** make Guardian truncated context neutral ([#454](https://github.com/caelis-labs/caelis/issues/454)) ([34cec1c](https://github.com/caelis-labs/caelis/commit/34cec1c2c42eeb43d9183a17881da5c3608bbda8))
* handle steering interruption without error notice ([#449](https://github.com/caelis-labs/caelis/issues/449)) ([66c124e](https://github.com/caelis-labs/caelis/commit/66c124ed150b2bd7da9dac3d303229394812b41d))
* **sandbox:** report invalid command working directories ([#455](https://github.com/caelis-labs/caelis/issues/455)) ([effb1a4](https://github.com/caelis-labs/caelis/commit/effb1a406521c221becc3dcff52de610a7ee5d85))
* **tui:** align highlighted code blocks ([#446](https://github.com/caelis-labs/caelis/issues/446)) ([c05b833](https://github.com/caelis-labs/caelis/commit/c05b833c87860b996aa2c1e150943cc99e7eb189))
* **tui:** simplify themed markdown code blocks ([#453](https://github.com/caelis-labs/caelis/issues/453)) ([c66e647](https://github.com/caelis-labs/caelis/commit/c66e647f491d52af15f0ca81331e376abd900055))
* **updater:** isolate Windows PowerShell module lookup during raw updates ([#444](https://github.com/caelis-labs/caelis/issues/444)) ([295ad76](https://github.com/caelis-labs/caelis/commit/295ad7647e9179894d9ea4d64fb6b2f92a917021))

## [0.97.1](https://github.com/caelis-labs/caelis/compare/v0.97.0...v0.97.1) (2026-12-19)


### Bug Fixes

* bump built-in Desktop World to v0.7.4 ([#442](https://github.com/caelis-labs/caelis/issues/442)) ([ef0fec7](https://github.com/caelis-labs/caelis/commit/ef0fec7ee943fe32e325a3189ceaa57d3f520e71))

## [0.97.0](https://github.com/caelis-labs/caelis/compare/v0.96.1...v0.97.0) (2026-12-18)


### ⚠ BREAKING CHANGES

* All native Sessions now share one runtime and resolver. Remove artifacts from profile tool sets. Use permitted files instead of resource uploads and PublishArtifact. Version 0.96.1 was the last writer. Version 0.97.0 keeps owner reads and original receipts.

### Bug Fixes

* bump built-in Desktop World to v0.7.3 ([#434](https://github.com/caelis-labs/caelis/issues/434)) ([da6b28a](https://github.com/caelis-labs/caelis/commit/da6b28aa51db93d849f9dc713f007aebbdb8908e))


### Documentation

* explain the unified Session upgrade and removal of resource writes ([#441](https://github.com/caelis-labs/caelis/issues/441)) ([950b9db](https://github.com/caelis-labs/caelis/commit/950b9db9765a66ff5f5598731d28ea505cbbcfb0))

## [0.96.1](https://github.com/caelis-labs/caelis/compare/v0.96.0...v0.96.1) (2026-12-17)


### Bug Fixes

* scope approved edits to the reviewed file and preserve OS diagnostics ([#429](https://github.com/caelis-labs/caelis/issues/429)) ([16601b3](https://github.com/caelis-labs/caelis/commit/16601b31978313317a04465ac4105bd008e750e7))
* **tui:** preserve bracketed paste across delayed terminal reads ([#430](https://github.com/caelis-labs/caelis/issues/430)) ([601b750](https://github.com/caelis-labs/caelis/commit/601b7500e693baff58ffa93dc986296c55d58173))
* **tui:** return from Linux text copy while the clipboard owner stays active ([#432](https://github.com/caelis-labs/caelis/issues/432)) ([ba021af](https://github.com/caelis-labs/caelis/commit/ba021afa65da9710c2d9963923c4dee04aef0a46))

## [0.96.0](https://github.com/caelis-labs/caelis/compare/v0.95.1...v0.96.0) (2026-12-17)


### Features

* **guardian:** add Luna Decisions and limit direct grants to one use ([#427](https://github.com/caelis-labs/caelis/issues/427)) ([d611fb3](https://github.com/caelis-labs/caelis/commit/d611fb3ddcf5daba74e481389b458f5613ac39c4))
* **tui:** add a two-pane Sessions workbench with durable pins and global search ([#426](https://github.com/caelis-labs/caelis/issues/426)) ([b507ca5](https://github.com/caelis-labs/caelis/commit/b507ca5b179dc4575b4f4baf348a0bd1f5bdfe63))

## [0.95.1](https://github.com/caelis-labs/caelis/compare/v0.95.0...v0.95.1) (2026-12-15)


### Bug Fixes

* **runtime:** guard assembled requests and refresh checkpoint context estimates ([#417](https://github.com/caelis-labs/caelis/issues/417)) ([bd28138](https://github.com/caelis-labs/caelis/commit/bd28138ce9f70bda9be140bb5d4007245cce7ca5))
* **tui:** show submitted input immediately and reconcile by operation ([#418](https://github.com/caelis-labs/caelis/issues/418)) ([3cf0e04](https://github.com/caelis-labs/caelis/commit/3cf0e04ae2b60da07ed9d92ebdf7d9c6e7e3d84d))
* verify R2 before publishing npm in a separate job ([#419](https://github.com/caelis-labs/caelis/issues/419)) ([cf6e3c5](https://github.com/caelis-labs/caelis/commit/cf6e3c5f500a2d5ba709321c97fa830271642adb))

## [0.95.0](https://github.com/caelis-labs/caelis/compare/v0.94.1...v0.95.0) (2026-12-15)


### Features

* **control:** pin MCP source consent to explicit profile tools and operations ([#412](https://github.com/caelis-labs/caelis/issues/412)) ([f2453f8](https://github.com/caelis-labs/caelis/commit/f2453f8f1744d07d892d3fcbc1080558b27a8f07))


### Bug Fixes

* isolate session admission and streamline Windows prompt and tool persistence ([#413](https://github.com/caelis-labs/caelis/issues/413)) ([8e846e2](https://github.com/caelis-labs/caelis/commit/8e846e218d1c6b8fe3628ee4a7650e300a4ee45c))

## [0.94.1](https://github.com/caelis-labs/caelis/compare/v0.94.0...v0.94.1) (2026-12-14)


### Bug Fixes

* accept slash-separated PublishArtifact paths on Windows ([#394](https://github.com/caelis-labs/caelis/issues/394)) ([47c2414](https://github.com/caelis-labs/caelis/commit/47c24148acf0c638407b1613873c0bf4cfdcd183))
* isolate file Session WAL recovery across sessions ([#391](https://github.com/caelis-labs/caelis/issues/391)) ([260a0b4](https://github.com/caelis-labs/caelis/commit/260a0b4fd91c0db9bda9c76938b25b0f4a591a1d))
* keep TUI image paste responsive and bound to its draft ([#397](https://github.com/caelis-labs/caelis/issues/397)) ([f92e0ab](https://github.com/caelis-labs/caelis/commit/f92e0ab8a7fc19eb808ad0d935dede750ad9cc9e))
* preserve Control Turn failure codes and correlate fence diagnostics ([#392](https://github.com/caelis-labs/caelis/issues/392)) ([38a481e](https://github.com/caelis-labs/caelis/commit/38a481eb81d000b7b9e7f35539ebe6c298465365))
* preserve Host command outcomes across cancellation ([#395](https://github.com/caelis-labs/caelis/issues/395)) ([ec0e66a](https://github.com/caelis-labs/caelis/commit/ec0e66ae9e687d8e8dab98a738584c7de4453eb8))
* preserve user authority and current evidence in Guardian Host reviews ([#406](https://github.com/caelis-labs/caelis/issues/406)) ([d3f5614](https://github.com/caelis-labs/caelis/commit/d3f56142c0df52d862ce2f17081d8d7f180fde09))
* recheck pending Guardian decisions and bind command retry evidence ([#402](https://github.com/caelis-labs/caelis/issues/402)) ([0127f13](https://github.com/caelis-labs/caelis/commit/0127f134780a5eb52dc863c6960b09672e5b6728))
* report live Worker execution in the Sessions list ([#393](https://github.com/caelis-labs/caelis/issues/393)) ([29082f3](https://github.com/caelis-labs/caelis/commit/29082f3e4cc9e9011d1f1dcedcbe9e3ff090dc42))
* **runtime:** recover timed-out tool result writes without replaying effects ([#400](https://github.com/caelis-labs/caelis/issues/400)) ([157c509](https://github.com/caelis-labs/caelis/commit/157c50947112042a5c34ff8b684f089f310d7830)), closes [#383](https://github.com/caelis-labs/caelis/issues/383)

## [0.94.0](https://github.com/caelis-labs/caelis/compare/v0.93.4...v0.94.0) (2026-12-12)


### Features

* add GPT-6.3 Astra and capability-gated audio input, update ACP Go SDK ([#377](https://github.com/caelis-labs/caelis/issues/377)) ([b587497](https://github.com/caelis-labs/caelis/commit/b587497f5b875d89625e162bc9c4e480b1075671))


### Bug Fixes

* adapt media history to model switches and preserve Code Mode failures ([#378](https://github.com/caelis-labs/caelis/issues/378)) ([02897da](https://github.com/caelis-labs/caelis/commit/02897dab76b7b36efb783555c3cb7383197493b1))
* bump built-in Desktop World to v0.7.2 ([#379](https://github.com/caelis-labs/caelis/issues/379)) ([b7b6b25](https://github.com/caelis-labs/caelis/commit/b7b6b25e4b10a78de02b5f5aa72679b4ac1c0b4b))
* preserve session history across tool replay and reconnects ([#375](https://github.com/caelis-labs/caelis/issues/375)) ([2c97cfd](https://github.com/caelis-labs/caelis/commit/2c97cfddd8cd6b8b139d5cda4a4b8e8ac9f5a9ae))

## [0.93.4](https://github.com/caelis-labs/caelis/compare/v0.93.3...v0.93.4) (2026-12-11)


### Bug Fixes

* **acp:** preserve partial usage updates with acp-go-sdk v1.12.0 ([#371](https://github.com/caelis-labs/caelis/issues/371)) ([a7f0d2b](https://github.com/caelis-labs/caelis/commit/a7f0d2bce692fa2c0bf9b9274914910433c7a8fd))
* bump built-in Desktop World to v0.7.1 ([#374](https://github.com/caelis-labs/caelis/issues/374)) ([ce6671d](https://github.com/caelis-labs/caelis/commit/ce6671d6d603352f708518e16a881c5dd36a78ea))
* return recoverable Code Mode tool failures as values ([#373](https://github.com/caelis-labs/caelis/issues/373)) ([413e3af](https://github.com/caelis-labs/caelis/commit/413e3af1f0e0b4db99a886652c2c04eba4fc1a25))

## [0.93.3](https://github.com/caelis-labs/caelis/compare/v0.93.2...v0.93.3) (2026-12-10)


### Bug Fixes

* isolate asynchronous compaction ownership per turn ([#369](https://github.com/caelis-labs/caelis/issues/369)) ([60f6153](https://github.com/caelis-labs/caelis/commit/60f6153c4863fa0ccaddac5f69384414ab424a66))
* preserve conditions and certainty during context compaction ([#368](https://github.com/caelis-labs/caelis/issues/368)) ([8b98491](https://github.com/caelis-labs/caelis/commit/8b9849128bf4bee6113abea0a391ed9ff236f4bb))

## [0.93.2](https://github.com/caelis-labs/caelis/compare/v0.93.1...v0.93.2) (2026-12-10)


### Bug Fixes

* **runtime:** preserve conversation continuity across context compaction ([#365](https://github.com/caelis-labs/caelis/issues/365)) ([5243043](https://github.com/caelis-labs/caelis/commit/5243043129fe2aaf3280a4421df7c077d08fabb3))
* **status:** stop reporting tolerated sandbox fallbacks as repair blockers ([#362](https://github.com/caelis-labs/caelis/issues/362)) ([091e17e](https://github.com/caelis-labs/caelis/commit/091e17e2aca32ca7770976ee8fb005fbb525f86a))

## [0.93.1](https://github.com/caelis-labs/caelis/compare/v0.93.0...v0.93.1) (2026-12-09)


### Bug Fixes

* keep Windows MXC startup responsive and restore local volume reads ([#360](https://github.com/caelis-labs/caelis/issues/360)) ([2747497](https://github.com/caelis-labs/caelis/commit/274749784bbd809324363e0c5e430968aa6719d0))

## [0.93.0](https://github.com/caelis-labs/caelis/compare/v0.92.1...v0.93.0) (2026-12-09)


### Features

* **windows:** prefer MXC for native sandbox execution ([fd0cf47](https://github.com/caelis-labs/caelis/commit/fd0cf4757dc137b47aa9cd7b5101ffeced03c230))


### Bug Fixes

* **control:** unify profiled Session lifecycle ([#355](https://github.com/caelis-labs/caelis/issues/355)) ([22c4dda](https://github.com/caelis-labs/caelis/commit/22c4ddabfefdb61ed32f9dd9fbd674d62d76bf6d))
* harden Windows sandbox and profile release paths ([#358](https://github.com/caelis-labs/caelis/issues/358)) ([d63e2e3](https://github.com/caelis-labs/caelis/commit/d63e2e37a47bf4e105a2625490ad2d655db6968a))
* **windows:** prefer compatible PowerShell 7 ([#350](https://github.com/caelis-labs/caelis/issues/350)) ([57f13ad](https://github.com/caelis-labs/caelis/commit/57f13ad5a2d608052213f811afbc9e7fa981a9a9))

## [0.92.1](https://github.com/caelis-labs/caelis/compare/v0.92.0...v0.92.1) (2026-12-02)


### Bug Fixes

* **acp:** route agent commands and reconcile collaboration in the TUI ([#347](https://github.com/caelis-labs/caelis/issues/347)) ([08e2de0](https://github.com/caelis-labs/caelis/commit/08e2de0c6219a4d676c4d31e182af154a92e1b3e))
* **control:** inherit the Host command environment for Shell ([#345](https://github.com/caelis-labs/caelis/issues/345)) ([c11e2b5](https://github.com/caelis-labs/caelis/commit/c11e2b5800a1e1079e52ff86f75a3d4101624246))

## [0.92.0](https://github.com/caelis-labs/caelis/compare/v0.91.1...v0.92.0) (2026-12-02)


### ⚠ BREAKING CHANGES

* **control:** Core v0.91.1 is the last release that writes client-authored profile.instructions. Core v0.92.0 stops writing that field and retains historical profiles and operation receipts. Supply task-specific constraints in the ordinary user prompt.

### Features

* **control:** support external ACP models in public Session profiles ([#344](https://github.com/caelis-labs/caelis/issues/344)) ([c483b69](https://github.com/caelis-labs/caelis/commit/c483b69bde9403c4e50320c3230ee7907d950bec))


### Bug Fixes

* **acp:** restore collaboration approvals and native TUI rendering ([#342](https://github.com/caelis-labs/caelis/issues/342)) ([392b7c4](https://github.com/caelis-labs/caelis/commit/392b7c47233e81b170cb73f0569f0b06160c0433))

## [0.91.1](https://github.com/caelis-labs/caelis/compare/v0.91.0...v0.91.1) (2026-12-01)


### Bug Fixes

* **acp:** restore the native Antigravity preset ([#338](https://github.com/caelis-labs/caelis/issues/338)) ([c0c96bf](https://github.com/caelis-labs/caelis/commit/c0c96bf0981459ac53dca4b673f91aa4dacf0dfe))
* adapt built-in Desktop World to v0.7.0 ([#340](https://github.com/caelis-labs/caelis/issues/340)) ([ac04bdc](https://github.com/caelis-labs/caelis/commit/ac04bdc8c98fd7405abf89cdcaa5559e16fdcd48))
* preserve the request prefix during compaction ([#336](https://github.com/caelis-labs/caelis/issues/336)) ([15787e3](https://github.com/caelis-labs/caelis/commit/15787e37096a55abe8b3a99f9860880a9746d509))

## [0.91.0](https://github.com/caelis-labs/caelis/compare/v0.90.0...v0.91.0) (2026-11-30)


### Features

* **acp:** negotiate standard ACP v2 on product endpoints ([a1322aa](https://github.com/caelis-labs/caelis/commit/a1322aa822d5aa923812add255385bd7fc54dd56))
* **session:** select Desktop World with computer_use ([#334](https://github.com/caelis-labs/caelis/issues/334)) ([ae1bd57](https://github.com/caelis-labs/caelis/commit/ae1bd5745743020572c948a46010ad3d1d128f53))


### Bug Fixes

* bump built-in Desktop World to v0.6.5 ([#333](https://github.com/caelis-labs/caelis/issues/333)) ([67c83d2](https://github.com/caelis-labs/caelis/commit/67c83d2d2f4a9c36cbf464b9fa5dd9b5e8ea4ae8))
* prepare direct Session tools during runtime assembly ([#331](https://github.com/caelis-labs/caelis/issues/331)) ([36bfa90](https://github.com/caelis-labs/caelis/commit/36bfa904fc281a80dfc4b7e66675eb5448b02fc0))

## [0.90.0](https://github.com/caelis-labs/caelis/compare/v0.89.1...v0.90.0) (2026-11-29)


### ⚠ BREAKING CHANGES

* Opening a Store upgrades it to schema 5. Returning to an older Host requires restoring a complete pre-upgrade Store backup.

### Features

* **control:** select Session Profile tool sets ([#326](https://github.com/caelis-labs/caelis/issues/326)) ([9fbe5af](https://github.com/caelis-labs/caelis/commit/9fbe5af3a0c2e38b23e928b0a91c71b94870ebf7))


### Bug Fixes

* fence Store upgrades and isolate Windows sandbox repair ([#327](https://github.com/caelis-labs/caelis/issues/327)) ([57279f7](https://github.com/caelis-labs/caelis/commit/57279f7d51a63f159c794c26646b224be433a669))
* **runtime:** improve tool feedback and command retry evidence ([#325](https://github.com/caelis-labs/caelis/issues/325)) ([b3af4ff](https://github.com/caelis-labs/caelis/commit/b3af4ffef2bc34c14404afafdb1b71626002b247))
* **runtime:** preserve active work during context compaction ([#328](https://github.com/caelis-labs/caelis/issues/328)) ([ab7de0d](https://github.com/caelis-labs/caelis/commit/ab7de0d0ac9a16fa66aed2ef55797ffa4472387c))
* **windows:** preserve ACL receipts across short and long paths ([#329](https://github.com/caelis-labs/caelis/issues/329)) ([3601031](https://github.com/caelis-labs/caelis/commit/3601031056efeb932b3a06f3ca51e24ba388fa31))
* **windows:** repair sandbox ACLs in the addressed workspace and linked worktrees ([#323](https://github.com/caelis-labs/caelis/issues/323)) ([005c52d](https://github.com/caelis-labs/caelis/commit/005c52dcea4d4f52664585300d5a2bcc211ef8a7))

## [0.89.1](https://github.com/caelis-labs/caelis/compare/v0.89.0...v0.89.1) (2026-11-28)


### Bug Fixes

* **control:** keep Session interrupts and steering responsive ([#321](https://github.com/caelis-labs/caelis/issues/321)) ([7ec29de](https://github.com/caelis-labs/caelis/commit/7ec29de2d6554c3ba524118e23c75ced53d3b2d8))
* **runtime:** store session images as attachments and keep Code Mode handles usable ([#316](https://github.com/caelis-labs/caelis/issues/316)) ([8f58776](https://github.com/caelis-labs/caelis/commit/8f587762e2f6daa8d51179f8be39c0c7f508c1ed))
* **tui:** preserve Desktop World activity and readable results ([#318](https://github.com/caelis-labs/caelis/issues/318)) ([e410777](https://github.com/caelis-labs/caelis/commit/e4107772d2401dcff8a0496a098aa0fa7b0d7305))

## [0.89.0](https://github.com/caelis-labs/caelis/compare/v0.88.0...v0.89.0) (2026-11-28)


### Features

* **control:** execute standalone shell commands on a managed local host ([#312](https://github.com/caelis-labs/caelis/issues/312)) ([8b42b6f](https://github.com/caelis-labs/caelis/commit/8b42b6fe2ca4d7b7a820183f0880d61b9805ee16))


### Bug Fixes

* **acp:** remove built-in Antigravity integration ([#306](https://github.com/caelis-labs/caelis/issues/306)) ([66e503d](https://github.com/caelis-labs/caelis/commit/66e503df7ba890f779244e315584569ec446e4f8))
* bump built-in Desktop World and automate dependency pins ([#309](https://github.com/caelis-labs/caelis/issues/309)) ([47398f5](https://github.com/caelis-labs/caelis/commit/47398f5be563c30b4c1f315eb66f37e1e2419d40))
* **tui:** keep reasoning within Desktop World activity groups ([#308](https://github.com/caelis-labs/caelis/issues/308)) ([5387d06](https://github.com/caelis-labs/caelis/commit/5387d06118685b05ab2f8305972b8690ff02e71b))

## [0.88.0](https://github.com/caelis-labs/caelis/compare/v0.87.0...v0.88.0) (2026-11-27)


### Features

* **tui:** streamline /model and /team configuration drawers ([#303](https://github.com/caelis-labs/caelis/issues/303)) ([ac1d410](https://github.com/caelis-labs/caelis/commit/ac1d4101536c379b3dcbd73f5d1ad5bc444dff41))


### Bug Fixes

* bump built-in Desktop World to v0.6.3 ([#305](https://github.com/caelis-labs/caelis/issues/305)) ([0624c99](https://github.com/caelis-labs/caelis/commit/0624c991b2b2d988b8208d71c0f120cc9e12c0ac))

## [0.87.0](https://github.com/caelis-labs/caelis/compare/v0.86.2...v0.87.0) (2026-11-26)


### ⚠ BREAKING CHANGES

* **agent-sdk:** Agent SDK import paths and task, session, and tool contracts have changed. Update callers to the consolidated packages and the supported import list.

### Features

* **tui:** add a cross-workspace Sessions workbench ([#301](https://github.com/caelis-labs/caelis/issues/301)) ([bcc01cb](https://github.com/caelis-labs/caelis/commit/bcc01cbbef8126d0b66b73dfcef9f330c43fb6d0))
* **tui:** streamline team configuration ([#302](https://github.com/caelis-labs/caelis/issues/302)) ([6ab64ae](https://github.com/caelis-labs/caelis/commit/6ab64ae2d25584b7155be001abff46adf86577c7))


### Bug Fixes

* **runtime:** unify yielded command progress for models ([#298](https://github.com/caelis-labs/caelis/issues/298)) ([cd2bc84](https://github.com/caelis-labs/caelis/commit/cd2bc848b50b216faa0106f88a055ae217ae2343))


### Code Refactoring

* **agent-sdk:** slim SDK packages, decouple product dependencies, and accelerate tests ([#300](https://github.com/caelis-labs/caelis/issues/300)) ([10b55d3](https://github.com/caelis-labs/caelis/commit/10b55d3825e48fd686f30a08afdef975cf510e5b))

## [0.86.2](https://github.com/caelis-labs/caelis/compare/v0.86.1...v0.86.2) (2026-11-25)


### Bug Fixes

* **codemode:** allow redeclaring names across scripts ([#295](https://github.com/caelis-labs/caelis/issues/295)) ([cb6dda3](https://github.com/caelis-labs/caelis/commit/cb6dda3848a23dabf159ceb2d706d8fa72380f2f))
* complete Agent SDK correctness and simplification follow-ups ([#296](https://github.com/caelis-labs/caelis/issues/296)) ([42060a3](https://github.com/caelis-labs/caelis/commit/42060a3c4ea30ca47a609b87d14a92589d4af1fc))
* retry transient model errors after streamed output ([#290](https://github.com/caelis-labs/caelis/issues/290)) ([f543bda](https://github.com/caelis-labs/caelis/commit/f543bdaca8541768401b6021288317369ab1d988))

## [0.86.1](https://github.com/caelis-labs/caelis/compare/v0.86.0...v0.86.1) (2026-11-24)


### Bug Fixes

* recover Guardian approvals and isolate Gateway test resources ([#288](https://github.com/caelis-labs/caelis/issues/288)) ([f94e9af](https://github.com/caelis-labs/caelis/commit/f94e9af18de61fefcb9bf8b787025ac8c4e418d8))

## [0.86.0](https://github.com/caelis-labs/caelis/compare/v0.85.0...v0.86.0) (2026-11-24)


### ⚠ BREAKING CHANGES

* **control:** retire host tool callbacks ([#283](https://github.com/caelis-labs/caelis/issues/283))

### Features

* **control:** retire host tool callbacks ([#283](https://github.com/caelis-labs/caelis/issues/283)) ([0a9b3e4](https://github.com/caelis-labs/caelis/commit/0a9b3e40ed30a0f7a3bee33d18d1de21d9731496))


### Bug Fixes

* **mcp:** release serve connections with idle sessions ([#286](https://github.com/caelis-labs/caelis/issues/286)) ([42f4bf2](https://github.com/caelis-labs/caelis/commit/42f4bf28c241f73cddd7a82c2a8c668f68e27d02))
* **mcp:** share host connections and reap cancelled stdio startups ([#285](https://github.com/caelis-labs/caelis/issues/285)) ([9189bcd](https://github.com/caelis-labs/caelis/commit/9189bcda6dd92051fd6a271a2d04cf47a02cdc8f))

## [0.85.0](https://github.com/caelis-labs/caelis/compare/v0.84.1...v0.85.0) (2026-11-23)


### ⚠ BREAKING CHANGES

* **agent-sdk:** simplify session ownership and tool execution hooks ([#279](https://github.com/caelis-labs/caelis/issues/279))

### Features

* **agent-sdk:** simplify session ownership and tool execution hooks ([#279](https://github.com/caelis-labs/caelis/issues/279)) ([2a95c1e](https://github.com/caelis-labs/caelis/commit/2a95c1efbc04bf969e8b93d7656f5538ae09dd55))
* bundle Desktop World 0.6.0 on Linux ([#282](https://github.com/caelis-labs/caelis/issues/282)) ([2ab8703](https://github.com/caelis-labs/caelis/commit/2ab87033a5207f4ade5a6fd4b6502fe8dc9662e4))

## [0.84.1](https://github.com/caelis-labs/caelis/compare/v0.84.0...v0.84.1) (2026-11-22)


### Bug Fixes

* **tui:** group Desktop World activity by observed calls ([#276](https://github.com/caelis-labs/caelis/issues/276)) ([a57566a](https://github.com/caelis-labs/caelis/commit/a57566a63584187e2003ae6a46cba9d177470a08))

## [0.84.0](https://github.com/caelis-labs/caelis/compare/v0.83.1...v0.84.0) (2026-11-22)


### ⚠ BREAKING CHANGES

* **sdk:** simplify tool contracts and runtime lifecycle ownership ([#270](https://github.com/caelis-labs/caelis/issues/270))
* **sdk:** make tool results content-only ([#267](https://github.com/caelis-labs/caelis/issues/267))
* **sdk:** simplify tool contracts and preserve ordered effects ([#266](https://github.com/caelis-labs/caelis/issues/266))
* Read structured tool replies via body.data and plain text via body.text. tools.search resolves to a plain result object.

### Features

* expose Desktop World and improve Code Mode discovery ([#269](https://github.com/caelis-labs/caelis/issues/269)) ([5a73f6c](https://github.com/caelis-labs/caelis/commit/5a73f6c36f25dedc54ed5a99fbf7f8064af1a359))
* simplify Code Mode results and restore ACP command output ([#264](https://github.com/caelis-labs/caelis/issues/264)) ([9059441](https://github.com/caelis-labs/caelis/commit/905944152914ecf7cda1b74986b16a94422fe5bf))


### Bug Fixes

* honor committed context checkpoints ([#272](https://github.com/caelis-labs/caelis/issues/272)) ([732f0c1](https://github.com/caelis-labs/caelis/commit/732f0c1fbdd69c9ede0444502203ade690530810))
* **model:** preserve ordered Responses cache prefixes ([#275](https://github.com/caelis-labs/caelis/issues/275)) ([0bbd366](https://github.com/caelis-labs/caelis/commit/0bbd36664c8bc04758daa6c1e2b16c62dd626adc))
* **model:** send GPT-6.2 base instructions as developer input ([#271](https://github.com/caelis-labs/caelis/issues/271)) ([7c43a36](https://github.com/caelis-labs/caelis/commit/7c43a36e06fd251f4358e9b585b65f2c0c8ec3f2))
* replay historical tool receipts after upgrades ([#274](https://github.com/caelis-labs/caelis/issues/274)) ([02455f9](https://github.com/caelis-labs/caelis/commit/02455f9d9491c1dddb79d8025647da25dc487ebc))
* **tui:** summarize Desktop World activity ([#273](https://github.com/caelis-labs/caelis/issues/273)) ([80a3027](https://github.com/caelis-labs/caelis/commit/80a30274fcf1ea28de519fc9004f1bf003b8e036))


### Code Refactoring

* **sdk:** make tool results content-only ([#267](https://github.com/caelis-labs/caelis/issues/267)) ([0c35a29](https://github.com/caelis-labs/caelis/commit/0c35a297d7ad354e7a159647f9b905161e5b7747))
* **sdk:** simplify tool contracts and preserve ordered effects ([#266](https://github.com/caelis-labs/caelis/issues/266)) ([896d0e9](https://github.com/caelis-labs/caelis/commit/896d0e9cac63e6d6191393999ac064d0bfc7781f))
* **sdk:** simplify tool contracts and runtime lifecycle ownership ([#270](https://github.com/caelis-labs/caelis/issues/270)) ([d230e7f](https://github.com/caelis-labs/caelis/commit/d230e7ff14bc5337b993db2782e529b113f21a07))

## [0.83.1](https://github.com/caelis-labs/caelis/compare/v0.83.0...v0.83.1) (2026-11-19)


### Bug Fixes

* **runtime:** unify Task observations under bounded waits ([#261](https://github.com/caelis-labs/caelis/issues/261)) ([f48a4da](https://github.com/caelis-labs/caelis/commit/f48a4daeaf3d32f41e47f8456a85119bc65cf8d7))
* **tui:** preserve Markdown table alignment and line breaks ([#262](https://github.com/caelis-labs/caelis/issues/262)) ([09bbebd](https://github.com/caelis-labs/caelis/commit/09bbebd870e3d196ef5d020fa6aba38de0220ebb))

## [0.83.0](https://github.com/caelis-labs/caelis/compare/v0.82.0...v0.83.0) (2026-11-19)


### Features

* **acp:** upgrade SDK to v1.8.0 and restore Antigravity ([#258](https://github.com/caelis-labs/caelis/issues/258)) ([3c651ff](https://github.com/caelis-labs/caelis/commit/3c651ffaa934084c0db9f147f04a7624b69f1003))
* **runtime:** hot-reload Session MCP servers and Skills ([#257](https://github.com/caelis-labs/caelis/issues/257)) ([0da4d07](https://github.com/caelis-labs/caelis/commit/0da4d07ea7818db8dc17b7442cd5f6b08c54c124))


### Bug Fixes

* **plugin:** bump bundled Desktop World to v0.5.3 ([#259](https://github.com/caelis-labs/caelis/issues/259)) ([768ecbc](https://github.com/caelis-labs/caelis/commit/768ecbc9d46881767b435aad94a30e1ba830f3c5))
* **runtime:** decouple command Tasks from Code Mode scripts ([#255](https://github.com/caelis-labs/caelis/issues/255)) ([675869f](https://github.com/caelis-labs/caelis/commit/675869fbaa78715ba07068a424f85f77e1a5bb8d))

## [0.82.0](https://github.com/caelis-labs/caelis/compare/v0.81.2...v0.82.0) (2026-11-18)


### ⚠ BREAKING CHANGES

* **policy:** SDK MCPGrantStore and retired Runtime/ServerSpec source-trust and grant APIs are removed. Embedders supply their final Policy explicitly; no compatibility alias revives the removed gate.

### Features

* **sdk:** replace guardrails with typed lifecycle hooks ([#243](https://github.com/caelis-labs/caelis/issues/243)) ([fdbab17](https://github.com/caelis-labs/caelis/commit/fdbab17cc845912e2d34c79d9607a994a5d0841e))
* **tui:** improve the welcome card and slash commands ([#249](https://github.com/caelis-labs/caelis/issues/249)) ([ee9222a](https://github.com/caelis-labs/caelis/commit/ee9222a25d2b0fe597bed5aaeac4765407d41f98))
* **tui:** streamline model and ACP connection workflows ([#252](https://github.com/caelis-labs/caelis/issues/252)) ([77d2ed9](https://github.com/caelis-labs/caelis/commit/77d2ed9f2219cf708769a17ec5118882fa1f7a84))


### Bug Fixes

* **codemode:** remove tool argument byte budgets ([#237](https://github.com/caelis-labs/caelis/issues/237)) ([1556985](https://github.com/caelis-labs/caelis/commit/15569853051ca5ce05b0765c81ffff21b1f7454e))
* **codemode:** tolerate console calls and clarify js_exec usage ([#250](https://github.com/caelis-labs/caelis/issues/250)) ([786b4c0](https://github.com/caelis-labs/caelis/commit/786b4c0f0c637591a94a8fa261611a619735b4ac))
* **guardian:** bound approval context and preserve user intent ([#253](https://github.com/caelis-labs/caelis/issues/253)) ([d306311](https://github.com/caelis-labs/caelis/commit/d30631113e904615eb6ceba3fa4d4c1404166555))
* **policy:** unify MCP approvals and adopt DTW atomic ([e4093c6](https://github.com/caelis-labs/caelis/commit/e4093c65572db8cee611b9109f70143d28b09730)), closes [#240](https://github.com/caelis-labs/caelis/issues/240)
* **runtime:** preserve trusted completion notices at model boundaries ([#246](https://github.com/caelis-labs/caelis/issues/246)) ([2fa3a27](https://github.com/caelis-labs/caelis/commit/2fa3a27a3b4a135303ea3f9763980429daa5dd55))
* **sdk:** preserve tool outcomes and incremental reasoning streams ([#244](https://github.com/caelis-labs/caelis/issues/244)) ([c2bedf8](https://github.com/caelis-labs/caelis/commit/c2bedf8c9fd57720ed74a9180b1504813cf18efc))
* **tui:** align Code Mode tool rows with direct calls ([#251](https://github.com/caelis-labs/caelis/issues/251)) ([594ba05](https://github.com/caelis-labs/caelis/commit/594ba052fdcc6018ff797d2ce2e12f65766a0832))
* **tui:** fold script results by visual rows and highlight JavaScript ([#235](https://github.com/caelis-labs/caelis/issues/235)) ([1dd71ee](https://github.com/caelis-labs/caelis/commit/1dd71eeb0590116ee66c1229ae28f652a8d61be4))
* **tui:** keep experimental controls visible and submit plugin manage ([#254](https://github.com/caelis-labs/caelis/issues/254)) ([7423ba9](https://github.com/caelis-labs/caelis/commit/7423ba9620485637f112d744ba04ae1549dd4263))

## [0.81.2](https://github.com/caelis-labs/caelis/compare/v0.81.1...v0.81.2) (2026-11-16)


### Bug Fixes

* **plugins:** isolate package failures and restore Windows sessions ([#233](https://github.com/caelis-labs/caelis/issues/233)) ([500283a](https://github.com/caelis-labs/caelis/commit/500283ab4e414a6612664c282d6d54d6533aace5))

## [0.81.1](https://github.com/caelis-labs/caelis/compare/v0.81.0...v0.81.1) (2026-11-16)


### Bug Fixes

* **model:** replace vulnerable imaging dependency ([#230](https://github.com/caelis-labs/caelis/issues/230)) ([5af2995](https://github.com/caelis-labs/caelis/commit/5af2995a4841e24c281fd7fe4b32460707c11a50))

## [0.81.0](https://github.com/caelis-labs/caelis/compare/v0.80.0...v0.81.0) (2026-11-15)


### Features

* **code-mode:** call Session tools by original names without search ([#219](https://github.com/caelis-labs/caelis/issues/219)) ([6db0843](https://github.com/caelis-labs/caelis/commit/6db0843a5f2d008519a22b0f6d01388f5c74d24d))

Code Mode can call a known current Session tool by its original name without a
search. The fixed non-Code Mode `mcp_call` entry still requires prior discovery;
source and schema changes retain their binding and approval checks.

## [0.80.0](https://github.com/caelis-labs/caelis/compare/v0.79.1...v0.80.0) (2026-11-14)


### Features

* **plugin:** embed DTW 0.5.0 with paired server and Skill names ([ccb667b](https://github.com/caelis-labs/caelis/commit/ccb667b9ae1d1ce0fc07e903cbfc04529129124b))


### Bug Fixes

* preserve Task producer and approval option authority ([#223](https://github.com/caelis-labs/caelis/issues/223)) ([532214b](https://github.com/caelis-labs/caelis/commit/532214bc3f4853dc46dbcd2ed1e80840bae628a9))
* **release:** handle AWS CLI error prefixes and recover R2 v0.79.1 ([#215](https://github.com/caelis-labs/caelis/issues/215)) ([b6e6e0d](https://github.com/caelis-labs/caelis/commit/b6e6e0d513cce6d7cb28b7df904b0092ec5b0335))

## [0.79.1](https://github.com/caelis-labs/caelis/compare/v0.79.0...v0.79.1) (2026-11-13)

This release carries forward the Code Mode and TUI improvements from v0.79.0, whose binary publication was stopped after notarization failed. The v0.79.0 tag remains unchanged.

SDK embedders upgrading from v0.78.1 must adapt `DiscoveryHost.Search` to `codemode.SearchRequest`; JavaScript string searches remain supported. Explicit ACP draft endpoints now require `schema-v2.0.0-alpha.15`; stable v1 remains the default.


### Bug Fixes

* **acp:** update SDK to v1.7.0 and preserve release artifacts ([#213](https://github.com/caelis-labs/caelis/issues/213)) ([825aeff](https://github.com/caelis-labs/caelis/commit/825aeff2217b76c9337e2c8eccd553880757e33e))

## [0.79.0](https://github.com/caelis-labs/caelis/compare/v0.78.1...v0.79.0) (2026-11-13)


### ⚠ BREAKING CHANGES

* SDK DiscoveryHost.Search now accepts codemode.SearchRequest instead of a query string. JavaScript string searches remain supported.

### Features

* improve js_exec usability and compact tool call display ([#210](https://github.com/caelis-labs/caelis/issues/210)) ([ceb2d8c](https://github.com/caelis-labs/caelis/commit/ceb2d8c8b34d3c6072d72e1bee790e211e852e49))


### Bug Fixes

* align TUI grapheme operations with renderer width ([#212](https://github.com/caelis-labs/caelis/issues/212)) ([37c08ef](https://github.com/caelis-labs/caelis/commit/37c08efb596ce60332ffd5f7db665f603caa1937))

## [0.78.1](https://github.com/caelis-labs/caelis/compare/v0.78.0...v0.78.1) (2026-11-11)


### Bug Fixes

* **tui:** show each script through shared tool disclosure ([#208](https://github.com/caelis-labs/caelis/issues/208)) ([6d23524](https://github.com/caelis-labs/caelis/commit/6d235241768ac6c1b0ce2f317cf666b85b234164))

## [0.78.0](https://github.com/caelis-labs/caelis/compare/v0.77.1...v0.78.0) (2026-11-11)

Adds Goja Code Mode for tool discovery and execution, with the official Desktop World 0.4.2 package bundled on macOS arm64 and Windows x64.

When upgrading from name-only MCP discovery, search again with `tools.search` in Code Mode or `tool_search` without it before calling tools. Historical Sessions and original receipts remain readable; upgrades do not replay unknown effects.

### Features

* add Goja Code Mode for tool discovery and execution ([#203](https://github.com/caelis-labs/caelis/issues/203)) ([a4514bf](https://github.com/caelis-labs/caelis/commit/a4514bf8a9e002148d111a63a96bf412abc7cb86))


### Bug Fixes

* **acp:** align SDK v1.6.0 and draft alpha.13 ([#200](https://github.com/caelis-labs/caelis/issues/200)) ([82f75f1](https://github.com/caelis-labs/caelis/commit/82f75f13f5aa38e94947d2d58d59f3fd9e008732))
* interrupt managed delegation trees from TUI Esc ([#207](https://github.com/caelis-labs/caelis/issues/207)) ([7558781](https://github.com/caelis-labs/caelis/commit/7558781403d9f9f2c2885dc149dcc553cae28fc6))
* keep Agent recovery alive and retire stale activity hints ([#196](https://github.com/caelis-labs/caelis/issues/196)) ([f0d81aa](https://github.com/caelis-labs/caelis/commit/f0d81aa6ceea51b767b3f7c5268379c93ee25d4f))
* select newer DTW package and pin v0.3.5 ([#198](https://github.com/caelis-labs/caelis/issues/198)) ([f7c2d61](https://github.com/caelis-labs/caelis/commit/f7c2d61ff370b346b0ebb83340d19e6796daa313))
* speed up long-session resume and preserve loading drafts ([#199](https://github.com/caelis-labs/caelis/issues/199)) ([3b3dc1e](https://github.com/caelis-labs/caelis/commit/3b3dc1e862b22dd5fbe6914155a10cc6c7c52b4d))


### Performance Improvements

* reduce collaboration polling task decoding ([#204](https://github.com/caelis-labs/caelis/issues/204)) ([a068fcd](https://github.com/caelis-labs/caelis/commit/a068fcd3778455cc4b4c96850ea07ee0c860d98e))
* reuse incremental status usage projections ([#202](https://github.com/caelis-labs/caelis/issues/202)) ([83743d3](https://github.com/caelis-labs/caelis/commit/83743d3396faf4fd36fb8768ed16d0a2cd97384d))


### Dependencies

* Update sjson to 1.2.7 and SQLite to 1.61.1 ([#206](https://github.com/caelis-labs/caelis/pull/206)).
* Require Go 1.26.11 for the net/http security update ([#207](https://github.com/caelis-labs/caelis/pull/207)).

## [0.77.1](https://github.com/caelis-labs/caelis/compare/v0.77.0...v0.77.1) (2026-11-03)

Bundles the complete official Desktop World 0.3.4 MCP+Skill plugin on macOS arm64 and Windows x64. An explicit Session package or enabled global DTW package still overrides the builtin fallback.

After upgrading, discover MCP tools again before use. Session history and original receipts remain readable; upgrades do not replay unknown effects.


### Bug Fixes

* **mcp:** hide Windows stdio server consoles ([#193](https://github.com/caelis-labs/caelis/issues/193)) ([d7f14de](https://github.com/caelis-labs/caelis/commit/d7f14de9ba361ad8b6f4ed9b8b2e0f18831ecba0))
* **plugins:** bundle Desktop World 0.3.4 ([#195](https://github.com/caelis-labs/caelis/issues/195)) ([d82ec59](https://github.com/caelis-labs/caelis/commit/d82ec59b5ec8f60db5952a28377c269faf0a9fd5))

### Dependencies

* Update Bubble Tea to 2.1.1, Goldmark to 1.8.7 and GenAI to 1.77.0 ([#190](https://github.com/caelis-labs/caelis/pull/190)).

## [0.77.0](https://github.com/caelis-labs/caelis/compare/v0.76.0...v0.77.0) (2026-11-03)


### ⚠ BREAKING CHANGES

* The embedded Desktop World package is upgraded to v0.3.3 and exposes apps/exec only; api/result are removed from that package and Core provides no compatibility executor. Explicit Session packages take precedence over enabled global DTW, which now overrides the embedded fallback for Profile Sessions and ordinary Workers too. Invalid selected packages fail explicitly. Historical Sessions remain readable but must discover MCP tools again before use.

### Features

* Select one complete Desktop World MCP/Skill package from explicit Session selection, enabled global DTW, then the embedded fallback. ([#191](https://github.com/caelis-labs/caelis/issues/191)) ([1313241](https://github.com/caelis-labs/caelis/commit/13132414ab0c0d77dc6b6350fabd937be0c53108))
* Fold long MCP output by visual rows and group consecutive DTW calls under Using Computer. Each call retains its real name, full arguments, result, approval controls and independent disclosure; Turn completion preserves user expansion choices.

## [0.76.0](https://github.com/caelis-labs/caelis/compare/v0.75.0...v0.76.0) (2026-11-01)


### Features

* provide built-in computer use across native Sessions ([#189](https://github.com/caelis-labs/caelis/issues/189)) ([c5767ea](https://github.com/caelis-labs/caelis/commit/c5767ea9a246faf0479675e262bdbba6b39de976))
* route MCP through fixed discovery and call entry points ([#186](https://github.com/caelis-labs/caelis/issues/186)) ([98e93f3](https://github.com/caelis-labs/caelis/commit/98e93f34561428ca7bcb1abfe6a463b473952b8b))


### Bug Fixes

* keep ToolSearch declaration stable across catalog changes ([#184](https://github.com/caelis-labs/caelis/issues/184)) ([b28448a](https://github.com/caelis-labs/caelis/commit/b28448a036844ae662b223f4f2d20aa743e5474e))
* preserve plugin source identity and complete multipart recovery ([#185](https://github.com/caelis-labs/caelis/issues/185)) ([029e933](https://github.com/caelis-labs/caelis/commit/029e93336f3926191ce860544ee85597e7f0fc56))
* retain desktop app approval on fixed MCP routing ([#187](https://github.com/caelis-labs/caelis/issues/187)) ([d15874f](https://github.com/caelis-labs/caelis/commit/d15874f759aae5736b5afecf1060186a23d700bf))

### Upgrade notes

* Computer use is built in on macOS arm64 and Windows x64 with the official DTW 0.2.3 MCP and Skill. App approval and OS permissions still apply. Existing user-installed desktop-world files and registration records are preserved; the fixed Core contribution is used without double loading.
* MCP calls use tool_search and mcp_call. Retained Session history remains readable, but resumed Sessions must discover tools again. Old discoveries are not carried forward, and uncertain operations are never replayed.
* Missing native.plugins inherits optional plugins; an explicit empty list disables optional plugins only. The fixed computer-use contribution and each Session's permission boundary remain separate.
* Native plugin selection uses Store schema 4. Older writers reject it. Rollback requires a complete pre-upgrade Store backup and reconciliation of later writes; replacing only the executable is insufficient.

## [0.75.0](https://github.com/caelis-labs/caelis/compare/v0.74.0...v0.75.0) (2026-10-30)


### ⚠ BREAKING CHANGES

* Valid legacy Application reviewer overrides remain creation evidence but no longer select execution models. Older Bot clients that compare effective reviewer-state to that historical field may reject this Core. New Bot requires runtime-agent-team-v1 and rejects older Core, including busy Hosts awaiting idle replacement. Upgrade compatible Bot and Runtime together.

### Features

* make Runtime Agent Team authoritative for all sessions ([#181](https://github.com/caelis-labs/caelis/issues/181)) ([b8132a5](https://github.com/caelis-labs/caelis/commit/b8132a5299f5133bb85d5a9c6bd155d0d1b5b5a8))


### Bug Fixes

* **acp:** complete SDK v1.5.2 and draft alpha.10 migration ([#180](https://github.com/caelis-labs/caelis/issues/180)) ([7b88f78](https://github.com/caelis-labs/caelis/commit/7b88f78427bba37506d3bf58711409e0eda9a886))
* **control:** expose only caller-resolvable approval heads ([#179](https://github.com/caelis-labs/caelis/issues/179)) ([0d87488](https://github.com/caelis-labs/caelis/commit/0d8748800bdd37064f140cf30b181fba1b3438c2))
* normalize chat history before binding request coverage ([#176](https://github.com/caelis-labs/caelis/issues/176)) ([9108d26](https://github.com/caelis-labs/caelis/commit/9108d267f64cfc5a9030e3fb21630e28d67b109a))
* **sandbox:** grant GOPATH/pkg/sumdb to sandboxed Go commands ([#178](https://github.com/caelis-labs/caelis/issues/178)) ([3821e32](https://github.com/caelis-labs/caelis/commit/3821e323b4a957895922b09503c877e87350f53e))

## [0.74.0](https://github.com/caelis-labs/caelis/compare/v0.73.3...v0.74.0) (2026-10-28)


### Features

* Preserve the actual in-context request prefix and complete tool batches during compaction. Reject truncated, filtered and unknown terminal responses without retrying or adopting an incomplete summary ([#170](https://github.com/caelis-labs/caelis/pull/170)).
* Offer independent `async_compact` and `idle_compact` opt-ins, both off by default. Idle compaction commits a checkpoint after a completed Turn remains idle for 60 seconds; the Host coordinates foreground preemption, shutdown and recovery. Saved settings apply at the next Runtime activation ([#170](https://github.com/caelis-labs/caelis/pull/170)).
* Always refresh MCP catalogs and retire unused tools after a durable canonical compact. The former `mcp_catalog_refresh` and `deferred_tool_retirement` settings are accepted and ignored for compatibility; they no longer appear in discovery or the editor ([#170](https://github.com/caelis-labs/caelis/pull/170)).
* Add cache breakpoints for the native Anthropic API and expose cache read/write presence and 5-minute/1-hour write breakdowns. Compatible routes do not acquire native breakpoints based on model names. Missing measurements remain distinct from zero, and TTL breakdowns do not increase totals ([#170](https://github.com/caelis-labs/caelis/pull/170)).

### Bug Fixes

* Keep Session status and diagnostics reads from canceling idle compaction while retaining Runtime lifetime during the read. Foreground work, configuration and shutdown retain their existing preemption authority ([#173](https://github.com/caelis-labs/caelis/pull/173)).
* Preserve the API's cache accounting basis through provider normalization. Context usage includes cache reads exactly once for native and compatible Anthropic routes and inclusive Responses usage, while retaining accurate cumulative totals and legacy-record compatibility ([#173](https://github.com/caelis-labs/caelis/pull/173)).

* Do not report a successful admission interrupt as an error when cancellation cleanup finishes before the interrupt returns. Preserve independent failures and unknown-outcome receipts ([#174](https://github.com/caelis-labs/caelis/pull/174)).

### Security

* Upgrade `golang.org/x/net` to `v0.62.0`, fixing reachable HTML parsing/rendering vulnerabilities [GO-2026-6860](https://pkg.go.dev/vuln/GO-2026-6860) and [GO-2026-6866](https://pkg.go.dev/vuln/GO-2026-6866) in WebFetch ([#170](https://github.com/caelis-labs/caelis/pull/170)).

## [0.73.3](https://github.com/caelis-labs/caelis/compare/v0.73.2...v0.73.3) (2026-10-27)


### Bug Fixes

* isolate child message outcomes and reconnect TUI output ([#169](https://github.com/caelis-labs/caelis/issues/169)) ([27c992e](https://github.com/caelis-labs/caelis/commit/27c992e643635b0fe88168ab058af4b1b3e3afa9))
* **models:** add GPT-6.1 Terra and refresh native catalog ([#167](https://github.com/caelis-labs/caelis/issues/167)) ([25f9eff](https://github.com/caelis-labs/caelis/commit/25f9efffae5a98532dffe9c36607d88073a57b31))

## [0.73.2](https://github.com/caelis-labs/caelis/compare/v0.73.1...v0.73.2) (2026-10-23)


### Bug Fixes

* Prepare images consistently across providers, preserve long-screenshot detail with overlapping crops and coordinate mappings, and reuse bounded image derivatives across turns. Keep original Session media intact and stop retrying permanent HTTP or Responses stream image errors ([#164](https://github.com/caelis-labs/caelis/pull/164)).
* Allow file edits in the sandbox's system temporary and scratch directories without redundant approval, retaining physical-path and sensitive-path protections ([#164](https://github.com/caelis-labs/caelis/pull/164)).
* Guide background servers and watchers toward immediate status reads and bounded readiness checks instead of waiting for process completion ([#164](https://github.com/caelis-labs/caelis/pull/164)).

### Security

* Require Go 1.26.10, which fixes the standard-library certificate verification issue [GO-2026-6809](https://pkg.go.dev/vuln/GO-2026-6809).

## [0.73.1](https://github.com/caelis-labs/caelis/compare/v0.73.0...v0.73.1) (2026-10-20)


### Bug Fixes

* **plugin:** trust Desktop World MCP sources across upgrades ([#163](https://github.com/caelis-labs/caelis/issues/163)) ([7514902](https://github.com/caelis-labs/caelis/commit/751490232720874a680699f5ad81090cb5e96f7a))
* **sdk:** avoid per-byte reflection in JSON validation and cloning ([#159](https://github.com/caelis-labs/caelis/issues/159)) ([a7e16c0](https://github.com/caelis-labs/caelis/commit/a7e16c09b7ca558c80641e3f0e6b1e621e64ce8c))
* **sdk:** share durable media within session events ([#162](https://github.com/caelis-labs/caelis/issues/162)) ([1e6cd9a](https://github.com/caelis-labs/caelis/commit/1e6cd9ad78070b7b5ba42c81a1416045d7a9bb0c))

## [0.73.0](https://github.com/caelis-labs/caelis/compare/v0.72.2...v0.73.0) (2026-10-20)

### Core Memory retirement

Core no longer opens the embedded Memory appliance, registers `Remember`/`Recall`, or runs Steward and Memory Verifier jobs ([#156](https://github.com/caelis-labs/caelis/pull/156)). **v0.72.2 is the last Core Memory writer; v0.73.0 is the first no-write release.** Existing Memory databases, WAL files, credentials and canonical Session history are retained without migration or deletion. Historical tool results remain readable.

Legacy `memory` configuration is preserved opaquely during unrelated saves. Retired role bindings are ignored when loading configuration and saved sets; direct bind/reset requests return HTTP 400 with a terminal rejected receipt. Compatibility readers remain until the supported upgrade floor excludes those writers and requests. Notebook, summaries, ordinary Session persistence and Bot-owned Memory retain their existing owners.

### Experimental Runtime controls

Three independent options are available through `/experimental` and the capability-negotiated Control API: background compaction, MCP catalog refresh and deferred tool retirement ([#157](https://github.com/caelis-labs/caelis/pull/157)). **All three default to off.** Saved values are Host-wide defaults applied at the next Runtime activation; an existing activation retains its effective values.

Tool retirement occurs only after a confirmed durable canonical compact. A ready summary is not a retirement signal. Configuration, catalog, permission and execution-fence checks guard checkpoint adoption; unknown writes retain their original identity and payload.

These features have deterministic Runtime, protocol, persistent replay and rendered-terminal regression coverage. Summary-model semantic fidelity, provider cache hits, monetary savings and production performance have not been established.

### Fixes and dependencies

- Drain native Windows sandbox refresh work before releasing Runtime ownership ([#152](https://github.com/caelis-labs/caelis/pull/152)).
- Update Anthropic Go SDK to 1.82.0, Gemini Go SDK to 1.75.0 and the VT test emulator to 0.1.0. Keep Gemini SDK automatic continuation disabled so additional billed generations cannot bypass the existing invocation boundary; preserve original stream errors and usage receipts ([#155](https://github.com/caelis-labs/caelis/pull/155)).

### Regression coverage

- Wait for authoritative Turn completion after TUI rendering ([#151](https://github.com/caelis-labs/caelis/pull/151)).
- Validate the current Desktop World single-exec Plugin contract with isolated fixtures ([#154](https://github.com/caelis-labs/caelis/pull/154)). This does not establish real desktop input or native GUI acceptance.

## [0.72.2](https://github.com/caelis-labs/caelis/compare/v0.72.1...v0.72.2) (2026-10-16)


### Bug Fixes

* keep CLI usable while shared Hosts upgrade ([#149](https://github.com/caelis-labs/caelis/issues/149)) ([5740fdc](https://github.com/caelis-labs/caelis/commit/5740fdcda75d966ac4873921375a24d4dfa7b486))

## [0.72.1](https://github.com/caelis-labs/caelis/compare/v0.72.0...v0.72.1) (2026-10-16)


### Bug Fixes

* tolerate npm propagation delays and publish platforms concurrently ([#147](https://github.com/caelis-labs/caelis/issues/147)) ([2aa6e5d](https://github.com/caelis-labs/caelis/commit/2aa6e5db17e616e1d54b029fbf778920494af78c))

## [0.72.0](https://github.com/caelis-labs/caelis/compare/v0.71.2...v0.72.0) (2026-10-15)


### ⚠ BREAKING CHANGES

* Remove Application registration, credentials, leases, routes and wire capabilities. Migrate Control Store schema 1/2 to 3 and reject legacy writers. Old Application clients must upgrade; a pre-unification Host needs one explicit restart after active work completes.

### Unified Control protocol

TUI and Bot now share one public OpenAPI schema, Host identity, Session/Turn owner and operation receipt contract. Explicit Session profiles retain application instructions, native tools, MCP/Skills, private working directories, workers, hot configuration, approvals, background grants and immutable resources. Unknown effects recover through their original receipts and are never replayed with replacement IDs.

**Breaking client change:** the independent Application protocol, registration, credentials, leases and capabilities are removed. Use a migrated Bot build from caelis-labs/caelis-bot#178; old Application clients must upgrade. The released v0.71.2 line is the last Application writer; this release is the first unified-only writer. CLI embedding remains Bot #165.

**Store upgrade:** Control Store schema 1/2 migrates atomically to schema 3. Original Session/call/resource identities, immutable request bytes and uncertain outcomes are retained; legacy receipts are inert. Back up the complete stopped Store before the first launch. Older binaries cannot write schema 3, and executable downgrade does not undo migration. The isolated importer can be removed when the minimum supported Store reaches v3; archived evidence has independent retention.

**Host replacement:** managed startup can replace an idle Host while Bot/TUI remain subscribed, but it preserves active work. Existing pre-unification Hosts need one explicit `caelis service restart --store-dir <Store>` after their work finishes. Installation alone does not switch a running Host. Compatible clients continue to share one Store writer.

Validation includes full Core/Bot suites, native process integration and restart, isolated macOS onboarding/recovery with a synthetic provider, and separate real DeepSeek `deepseek-flash` acceptance for files, resources, approvals, workers, background grants and request-level hot configuration. Live Fast behavior and Windows GUI acceptance are outside this verification.

### Features

* unify application surfaces on public Control sessions ([#146](https://github.com/caelis-labs/caelis/issues/146)) ([1497727](https://github.com/caelis-labs/caelis/commit/14977276308485baa3ec12453b69372fc42831d6))


### Bug Fixes

* wait for npm publication metadata propagation ([#144](https://github.com/caelis-labs/caelis/issues/144)) ([a9e69ba](https://github.com/caelis-labs/caelis/commit/a9e69ba0e0f4c3e05df94b812ec6eca1783baaec))

## [0.71.2](https://github.com/caelis-labs/caelis/compare/v0.71.1...v0.71.2) (2026-10-15)


### Bug Fixes

* **control:** converge shared schema and application receipts ([#142](https://github.com/caelis-labs/caelis/issues/142)) ([105fd49](https://github.com/caelis-labs/caelis/commit/105fd491f9ac0904c1a118add70775d96cbd6f39))
* restore Developer ID signing and recover v0.71.1 release ([#139](https://github.com/caelis-labs/caelis/issues/139)) ([40baada](https://github.com/caelis-labs/caelis/commit/40baada2990c9315d15bacab45990c4876a73b32))
* resume v0.71.1 publication from accepted signing artifacts ([#141](https://github.com/caelis-labs/caelis/issues/141)) ([bd5f84c](https://github.com/caelis-labs/caelis/commit/bd5f84c6e826e69ec293b90356817e001d7b7dde))

## [0.71.1](https://github.com/caelis-labs/caelis/compare/v0.71.0...v0.71.1) (2026-10-13)


### Bug Fixes

* **guardian:** tolerate explanatory assessment fields ([#134](https://github.com/caelis-labs/caelis/issues/134)) ([13083a3](https://github.com/caelis-labs/caelis/commit/13083a3a712c8c5574ec49f8ca833d6317d66fa6)), closes [#133](https://github.com/caelis-labs/caelis/issues/133)
* isolate extensions and make signed releases retry-safe ([#136](https://github.com/caelis-labs/caelis/issues/136)) ([08ae885](https://github.com/caelis-labs/caelis/commit/08ae8851aa094ed9ec66aced6e7f59de65d3bab3))

## [0.71.0](https://github.com/caelis-labs/caelis/compare/v0.70.0...v0.71.0) (2026-10-12)


### Features

* **cli:** expose headless local plugin lifecycle ([#131](https://github.com/caelis-labs/caelis/issues/131)) ([c493a5e](https://github.com/caelis-labs/caelis/commit/c493a5e581979d8403ad916dc5f02f389d76d3f1)), closes [#129](https://github.com/caelis-labs/caelis/issues/129)
* **model:** unify connection onboarding and separate route labels ([#130](https://github.com/caelis-labs/caelis/issues/130)) ([14128ca](https://github.com/caelis-labs/caelis/commit/14128ca9e8c53913f2d7398d566a319ec2b2dbcb))


### Bug Fixes

* **models:** align Sol context and refresh recommendations ([5ae94c2](https://github.com/caelis-labs/caelis/commit/5ae94c270de4e9b2ace088591812e50e585cfaaf))
* **models:** refresh context defaults and provider catalogs ([a850c50](https://github.com/caelis-labs/caelis/commit/a850c509bb3ecec4a0004546b50a53a1c2939307))
* **models:** refresh routed metadata and thinking contracts ([ab7a269](https://github.com/caelis-labs/caelis/commit/ab7a2698d6d6cdf81e21149386aee0a37de98023))
* resolve connection review findings and trim legacy support ([2af0787](https://github.com/caelis-labs/caelis/commit/2af07870ef2923a07bf775ba37bfed1114e3a13f))
* **tui:** avoid duplicate child summaries and require model checks ([#132](https://github.com/caelis-labs/caelis/issues/132)) ([24608a3](https://github.com/caelis-labs/caelis/commit/24608a394f0087b9a19fd5256a74e73d9712b430))

## [0.70.0](https://github.com/caelis-labs/caelis/compare/v0.69.1...v0.70.0) (2026-10-11)


### Features

* add pinned ACP v2 and shared Application projections ([dc4cbc8](https://github.com/caelis-labs/caelis/commit/dc4cbc8a39286ba923d1a92562a3a950d90231f5))


### Bug Fixes

* preserve draft session revisions and structured tool projections ([bff506c](https://github.com/caelis-labs/caelis/commit/bff506c2f09cf6987be21b5e9b9a1d9c218821cf))

## [0.69.1](https://github.com/caelis-labs/caelis/compare/v0.69.0...v0.69.1) (2026-10-10)


### Bug Fixes

* **runtime:** require scoped approval for MCP calls ([#121](https://github.com/caelis-labs/caelis/issues/121)) ([93fc125](https://github.com/caelis-labs/caelis/commit/93fc1257b9dd1d5db407fdb01f1600c44e5a764a))

## [0.69.0](https://github.com/caelis-labs/caelis/compare/v0.68.0...v0.69.0) (2026-10-09)


### Features

* **application:** complete Turn from terminal callback result ([#117](https://github.com/caelis-labs/caelis/issues/117)) ([b9923a9](https://github.com/caelis-labs/caelis/commit/b9923a9a819ffe08f225d0135a9385f860252fba)), closes [#116](https://github.com/caelis-labs/caelis/issues/116)
* **mcp:** expose accepted tool descriptions in status ([#114](https://github.com/caelis-labs/caelis/issues/114)) ([fc40797](https://github.com/caelis-labs/caelis/commit/fc407972e504e95e92fcc2009b1660a8a30e178a))
* **plugin:** Agent Plugins 1.0 MCP compatibility and bounded tool media ([#119](https://github.com/caelis-labs/caelis/issues/119)) ([8e5d75b](https://github.com/caelis-labs/caelis/commit/8e5d75b197ea5d398ec603b14656462a24389b4b))

  Plugin MCP results now retain bounded PNG/JPEG images and structured receipts. The official Go MCP SDK is pinned to its unreleased upstream commit `3785c500b581` (`v1.8.1-0.20260916072216-3785c500b581`) to preserve large JSON integers. MCP OAuth client sign-in remains deferred until Core has a consent callback and protected token store.


### Bug Fixes

* stream ToolSearch and cover full scoped MCP catalogs ([#111](https://github.com/caelis-labs/caelis/issues/111)) ([073a662](https://github.com/caelis-labs/caelis/commit/073a662ae2d6e39de33314dffe4d3c7a30b70684))
* **toolsearch:** handle bounded parallel schema inspections ([#118](https://github.com/caelis-labs/caelis/issues/118)) ([6cf3bc9](https://github.com/caelis-labs/caelis/commit/6cf3bc978349556099ad8c5b3da7e33f07203009))

## [0.68.0](https://github.com/caelis-labs/caelis/compare/v0.67.2...v0.68.0) (2026-10-08)


### Features

* **toolsearch:** add restricted semantic discovery ([#108](https://github.com/caelis-labs/caelis/issues/108)) ([75a8051](https://github.com/caelis-labs/caelis/commit/75a80511dfa887c406340f4c531e1963e3ab4034))

## [0.67.2](https://github.com/caelis-labs/caelis/compare/v0.67.1...v0.67.2) (2026-10-08)


### Bug Fixes

* enable native Windows application execution ([#105](https://github.com/caelis-labs/caelis/issues/105)) ([c2de3c8](https://github.com/caelis-labs/caelis/commit/c2de3c823cb6a4271a174ba5aa2ae08f5cb1c50e))

## [0.67.1](https://github.com/caelis-labs/caelis/compare/v0.67.0...v0.67.1) (2026-10-07)


### Bug Fixes

* **application:** publish atomic capability fields in v1 schema ([da36cd9](https://github.com/caelis-labs/caelis/commit/da36cd966d90e226acb8ece899beaec8cf9d6a80))

## [0.67.0](https://github.com/caelis-labs/caelis/compare/v0.66.0...v0.67.0) (2026-10-07)


### Features

* **application:** assemble explicit MCP and Skills per revision ([f9698de](https://github.com/caelis-labs/caelis/commit/f9698de1f8f5d3fafe4277b85921e9025098a850))


### Bug Fixes

* **gatewayapp:** retry idle Runtime retirement after Task read errors ([#99](https://github.com/caelis-labs/caelis/issues/99)) ([454f0e8](https://github.com/caelis-labs/caelis/commit/454f0e89aa61e0302c08f217ecf616d0c4682e1d))

## [0.66.0](https://github.com/caelis-labs/caelis/compare/v0.65.0...v0.66.0) (2026-10-02)


### Features

* **models:** add GPT-6.1 Sol and Claude Sonnet 5.5 ([#94](https://github.com/caelis-labs/caelis/issues/94)) ([51c0b19](https://github.com/caelis-labs/caelis/commit/51c0b19a9b139cffcf37a73443d91d2c290da804))


### Performance Improvements

* **application:** query indexed pending receipts in WaitCalls ([#93](https://github.com/caelis-labs/caelis/issues/93)) ([491138f](https://github.com/caelis-labs/caelis/commit/491138f8e1a10c29e0cbf656aeb7004b4b5492b4)), closes [#92](https://github.com/caelis-labs/caelis/issues/92)

## [0.65.0](https://github.com/caelis-labs/caelis/compare/v0.64.0...v0.65.0) (2026-09-28)


### ⚠ BREAKING CHANGES

* **runtime:** Unix command execution defaults to a non-login Bash shell and application commands inherit the configured user environment. Seatbelt SDK embeddings must dispatch the self-exec helper or provide a compatible HelperPath.

### Features

* **application:** expose composable Guardian auto-review ([#89](https://github.com/caelis-labs/caelis/issues/89)) ([c11e74b](https://github.com/caelis-labs/caelis/commit/c11e74b1ea44e8ff16ae3ffc440bca2bcabd762e))
* **runtime:** expose composable execution configuration ([#85](https://github.com/caelis-labs/caelis/issues/85)) ([bdebd8d](https://github.com/caelis-labs/caelis/commit/bdebd8d2d4bfe6b1bec455fca0f19da49b673c8f))


### Bug Fixes

* **runtime:** preserve invocation identity through approval review ([#91](https://github.com/caelis-labs/caelis/issues/91)) ([e8281aa](https://github.com/caelis-labs/caelis/commit/e8281aa7bb89b0ae330044eb5bd6a13916fd68fc))

## [0.64.0](https://github.com/caelis-labs/caelis/compare/v0.63.0...v0.64.0) (2026-09-28)


### Features

* **application:** support multimodal callback results ([#82](https://github.com/caelis-labs/caelis/issues/82)) ([369cd58](https://github.com/caelis-labs/caelis/commit/369cd58b6d26cfd43057e0393fcab7d7c2c84cd8))

## [0.63.0](https://github.com/caelis-labs/caelis/compare/v0.62.0...v0.63.0) (2026-09-27)


### Features

* **control:** expose scoped application model capabilities ([#80](https://github.com/caelis-labs/caelis/issues/80)) ([f3298a8](https://github.com/caelis-labs/caelis/commit/f3298a842315781702f6c8948a6c12d019711b40))


### Bug Fixes

* report yielded command exits without consuming task results ([#78](https://github.com/caelis-labs/caelis/issues/78)) ([dd1cb96](https://github.com/caelis-labs/caelis/commit/dd1cb96d58b6355a9b3eb8b6eddba530e911ae4b))

## [0.62.0](https://github.com/caelis-labs/caelis/compare/v0.61.0...v0.62.0) (2026-09-24)


### Features

* expose interactive Host model settings to clients ([#77](https://github.com/caelis-labs/caelis/issues/77)) ([395fe10](https://github.com/caelis-labs/caelis/commit/395fe102c53e0740b59f8138d81aac684c3d040f))
* share native Worker sessions across Bot and TUI ([#75](https://github.com/caelis-labs/caelis/issues/75)) ([276159e](https://github.com/caelis-labs/caelis/commit/276159e01ccfb588a65153db9195f570d10d0273))

## [0.61.0](https://github.com/caelis-labs/caelis/compare/v0.60.1...v0.61.0) (2026-09-23)


### ⚠ BREAKING CHANGES

* **application:** Remove legacy Bot Mode and its CLI/TUI, dedicated APIs, tools and scheduler without compatibility entry points. Applications own identity, Notebook, business tools and scheduling. Application Store schema 1 to 2 preserves bindings, Sessions, operation digests and receipts, callbacks and resource bytes; old native Sessions retain RunCommand/Task plus the resource bridge. Schema-1 binaries cannot open schema 2: stop the Host and keep a complete protected Store backup before upgrade when rollback is required. This migration is independent of embedded Memory. Installing a new binary does not activate an already-running Host. CWD/inherit/execution/permissions remain creation-bound; model/effort/tier/instructions/tools support hot configuration. Real-model and Fast positive-path acceptance remain pending. See docs/application-runtime.md and docs/release.md.

### Features

* **application:** replace Bot mode with generic application runtime ([#72](https://github.com/caelis-labs/caelis/issues/72)) ([4a3c059](https://github.com/caelis-labs/caelis/commit/4a3c05964d6d240ec55414e189205930588ef099))
* **bot:** add owned work and scoped desktop capabilities ([#67](https://github.com/caelis-labs/caelis/issues/67)) ([f3019f2](https://github.com/caelis-labs/caelis/commit/f3019f24bb412d39a9e0146d270837adf26d591b))
* **models:** add Claude Opus 5.5 and retire Opus 5 recommendations ([#71](https://github.com/caelis-labs/caelis/issues/71)) ([5aebbc6](https://github.com/caelis-labs/caelis/commit/5aebbc6a750b8b2d472a0987fbf2e0942062c6d9))
* **models:** support GPT-6 Sol and Luna ([#69](https://github.com/caelis-labs/caelis/issues/69)) ([e8f568e](https://github.com/caelis-labs/caelis/commit/e8f568e568114dfa56252672baad5551d3d9034b))


### Bug Fixes

* **application:** preserve native receipts and recover archive completion ([#73](https://github.com/caelis-labs/caelis/issues/73)) ([12d4924](https://github.com/caelis-labs/caelis/commit/12d49240feee60f841b9e69f27a77ce7ffb1a82f))
* **resume:** match equivalent workspace paths when listing sessions ([#70](https://github.com/caelis-labs/caelis/issues/70)) ([b4e2e72](https://github.com/caelis-labs/caelis/commit/b4e2e72fc4a2c1dced71cfc905852981aac6416e))

## [0.60.1](https://github.com/caelis-labs/caelis/compare/v0.60.0...v0.60.1) (2026-09-22)


### Bug Fixes

* **models:** refresh MiMo, Grok, and DeepSeek catalogs ([#65](https://github.com/caelis-labs/caelis/issues/65)) ([af85843](https://github.com/caelis-labs/caelis/commit/af8584342b65c383a9dee70aa82edeee474afcee))

## [0.60.0](https://github.com/caelis-labs/caelis/compare/v0.59.0...v0.60.0) (2026-09-21)


### Features

* add Antigravity ACP and background participant workflows ([#62](https://github.com/caelis-labs/caelis/issues/62)) ([f7c2b4b](https://github.com/caelis-labs/caelis/commit/f7c2b4bdd56f4bcfd78f9956ed246cb5e587e16d))

## [0.59.0](https://github.com/caelis-labs/caelis/compare/v0.58.0...v0.59.0) (2026-09-20)


### Features

* add Bot notebooks and streamline Jev screening ([#59](https://github.com/caelis-labs/caelis/issues/59)) ([84392cd](https://github.com/caelis-labs/caelis/commit/84392cd5e94e00fba45d6f301ac5fa4b677a948a))
* integrate Jev judgments with ToolSearch, Guardian and Memory ([#56](https://github.com/caelis-labs/caelis/issues/56)) ([f1ce9b4](https://github.com/caelis-labs/caelis/commit/f1ce9b44e728127a81b3a483e4295e885d1917d7))


### Bug Fixes

* gate Guardian screening on missing facts and visible violations ([#61](https://github.com/caelis-labs/caelis/issues/61)) ([eecc1e0](https://github.com/caelis-labs/caelis/commit/eecc1e0d90635ce3e284bbdfc92b846ce9f1d6ee))
* scope collaboration message display to each agent pane ([#60](https://github.com/caelis-labs/caelis/issues/60)) ([7034ad0](https://github.com/caelis-labs/caelis/commit/7034ad0f9df8fd7c0b00afeb0be1c2e5a6e4def5))
* **tui:** speed up resume and align agent message interactions ([#58](https://github.com/caelis-labs/caelis/issues/58)) ([0b1e0f2](https://github.com/caelis-labs/caelis/commit/0b1e0f2413378fcbcfb5a8bb45e110010ad5da56))

## [0.58.0](https://github.com/caelis-labs/caelis/compare/v0.57.0...v0.58.0) (2026-09-19)


### Features

* enable ACP controller collaboration and per-agent Fast mode ([#54](https://github.com/caelis-labs/caelis/issues/54)) ([5812568](https://github.com/caelis-labs/caelis/commit/58125688a5409a7bde199298d7d4c18d76e9574c))
* **tui:** unify slash interactions across work and bot modes ([#51](https://github.com/caelis-labs/caelis/issues/51)) ([cd13382](https://github.com/caelis-labs/caelis/commit/cd133824d8bef500f6c92751c522e2abddc969c9))


### Bug Fixes

* **acp:** preserve tool names with SDK v1.4.0 ([#53](https://github.com/caelis-labs/caelis/issues/53)) ([7ebba29](https://github.com/caelis-labs/caelis/commit/7ebba290d88649aeb16de2bd213b9446f3786925))
* address release review lifecycle and transcript regressions ([#55](https://github.com/caelis-labs/caelis/issues/55)) ([e386c27](https://github.com/caelis-labs/caelis/commit/e386c27050e55d43f70f6bd2df11fee94602d09a))

## [0.57.0](https://github.com/caelis-labs/caelis/compare/v0.56.1...v0.57.0) (2026-09-17)


### Features

* **bot:** add persistent tool-free Bot mode ([#44](https://github.com/caelis-labs/caelis/issues/44)) ([2a8e218](https://github.com/caelis-labs/caelis/commit/2a8e218b3bda89eaf35f3fe7227def8ab8e608b4))
* **tui:** split Agent message row clicks and bracket approval outcomes ([#47](https://github.com/caelis-labs/caelis/issues/47)) ([94eedbd](https://github.com/caelis-labs/caelis/commit/94eedbd2d0db0c6fb8a5a3315fecda7fdb23f404))


### Bug Fixes

* bound stream retention and restore approval replay ([#45](https://github.com/caelis-labs/caelis/issues/45)) ([f71bc03](https://github.com/caelis-labs/caelis/commit/f71bc0302902c740039a85e03d1315d4b21ac5a8))

## [0.56.1](https://github.com/caelis-labs/caelis/compare/v0.56.0...v0.56.1) (2026-09-15)


### Bug Fixes

* **ci:** stabilize ACP retry tests and remove redundant gates ([#43](https://github.com/caelis-labs/caelis/issues/43)) ([e6a176f](https://github.com/caelis-labs/caelis/commit/e6a176fe2aaea1c0a6244a10a7c995b505a2d1a1))
* prepare provider reviewers before ACP startup ([#40](https://github.com/caelis-labs/caelis/issues/40)) ([7b012ab](https://github.com/caelis-labs/caelis/commit/7b012ab36832f9d5464fab7ed7504936611aa360))
