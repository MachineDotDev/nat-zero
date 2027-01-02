# Changelog

## [0.10.1](https://github.com/MachineDotDev/nat-zero/compare/v0.10.0...v0.10.1) (2027-01-02)


### Bug Fixes

* bump the actions group across 1 directory with 4 updates ([#96](https://github.com/MachineDotDev/nat-zero/issues/96)) ([bc40b38](https://github.com/MachineDotDev/nat-zero/commit/bc40b382d26d9c554c394f1cdfa99df146587101))
* bump the go-lambda group in /cmd/lambda with 2 updates ([#97](https://github.com/MachineDotDev/nat-zero/issues/97)) ([592fc99](https://github.com/MachineDotDev/nat-zero/commit/592fc999fdc8c48634d423afb74f963fd8af2437))
* update mkdocs-material requirement from &gt;=9.8.2 to &gt;=9.8.3 in the docs group ([#95](https://github.com/MachineDotDev/nat-zero/issues/95)) ([0cca32c](https://github.com/MachineDotDev/nat-zero/commit/0cca32cd948367ecd0b7f9b329bdc9dff0a81646))

## [0.10.0](https://github.com/MachineDotDev/nat-zero/compare/v0.9.0...v0.10.0) (2027-01-01)


### Features

* **ami:** emit serial console SNAT readiness sentinels ([#99](https://github.com/MachineDotDev/nat-zero/issues/99)) ([60ecaa0](https://github.com/MachineDotDev/nat-zero/commit/60ecaa0a44e5fd2c7914d4e5b148deba800e95af))
* promote nat-zero AMI nat-zero-al2023-minimal-arm64-20270101-100028 ([#102](https://github.com/MachineDotDev/nat-zero/issues/102)) ([660713b](https://github.com/MachineDotDev/nat-zero/commit/660713b971aa036fe9782f023b89495b3ebf1f58))
* verify NAT SNAT readiness via EC2 console output before cutover ([#98](https://github.com/MachineDotDev/nat-zero/issues/98)) ([30a5119](https://github.com/MachineDotDev/nat-zero/commit/30a5119faa6ba6994723ee75c6dc31c4be8e1c84))


### Bug Fixes

* **test:** detect Lambda reserved-concurrency throttle from Reason field ([#101](https://github.com/MachineDotDev/nat-zero/issues/101)) ([c8903ae](https://github.com/MachineDotDev/nat-zero/commit/c8903aecab271ba27954adf376435f1a02c1739e))

## [0.9.0](https://github.com/MachineDotDev/nat-zero/compare/v0.8.0...v0.9.0) (2027-01-01)


### Features

* add blue/green 2-slot NAT cutover for zero-downtime upgrades ([#93](https://github.com/MachineDotDev/nat-zero/issues/93)) ([4790449](https://github.com/MachineDotDev/nat-zero/commit/479044997cc81ec09c58d1321053cfff91d32b3b))
* add ordered fallback instance_types for NAT launch and start ([#92](https://github.com/MachineDotDev/nat-zero/issues/92)) ([3bdbf92](https://github.com/MachineDotDev/nat-zero/commit/3bdbf92e7e65b9c3c98a083f131d6c828d1036d5))


### Bug Fixes

* bump golang.org/x/text from 0.37.0 to 0.39.0 in /tests/integration ([#89](https://github.com/MachineDotDev/nat-zero/issues/89)) ([345a1c8](https://github.com/MachineDotDev/nat-zero/commit/345a1c806f5f0a3aa08dbec55ce1545b6ee2eb20))


### Documentation

* add c8gn.medium and sync Copilot review ruleset docs ([#90](https://github.com/MachineDotDev/nat-zero/issues/90)) ([cbecbc2](https://github.com/MachineDotDev/nat-zero/commit/cbecbc28e9f630e414bbecc73dbd23ed1597a943))

## [0.8.0](https://github.com/MachineDotDev/nat-zero/compare/v0.7.0...v0.8.0) (2027-01-01)


### Features

* promote nat-zero AMI nat-zero-al2023-minimal-arm64-20261230-063541 and test c8gn.medium ([#88](https://github.com/MachineDotDev/nat-zero/issues/88)) ([e834c36](https://github.com/MachineDotDev/nat-zero/commit/e834c36ed954bebfcffb16daec37887ee1b119c5))


### Bug Fixes

* **ami:** remove disabled me-south-1 from Packer copy regions ([#87](https://github.com/MachineDotDev/nat-zero/issues/87)) ([b0c913a](https://github.com/MachineDotDev/nat-zero/commit/b0c913a37bfe952bb8cc9cc34aa88388e2be559c))
* **ami:** resolve SNAT interfaces by EC2 device index ([#85](https://github.com/MachineDotDev/nat-zero/issues/85)) ([29594ac](https://github.com/MachineDotDev/nat-zero/commit/29594ac79f9509c7858e77b3d0c495bf259394c9))

## [0.7.0](https://github.com/MachineDotDev/nat-zero/compare/v0.6.0...v0.7.0) (2026-12-21)


### Features

* instance_type_by_az for per-AZ NAT instance types ([#84](https://github.com/MachineDotDev/nat-zero/issues/84)) ([7c27e33](https://github.com/MachineDotDev/nat-zero/commit/7c27e33acbe9a0a0ae5a4334914e90f6a118a23d))


### Bug Fixes

* bump the go-lambda group across 1 directory with 5 updates ([#74](https://github.com/MachineDotDev/nat-zero/issues/74)) ([6120a99](https://github.com/MachineDotDev/nat-zero/commit/6120a99e716ea70f721e0583da569aab040d7f65))

## [0.6.0](https://github.com/MachineDotDev/nat-zero/compare/v0.5.5...v0.6.0) (2026-11-22)


### Features

* always_on_azs keeps the NAT running in chosen AZs ([#79](https://github.com/MachineDotDev/nat-zero/issues/79)) ([56b1f1c](https://github.com/MachineDotDev/nat-zero/commit/56b1f1c4fc7fc7b2617909af230468c92eaaa3b0))

## [0.5.5](https://github.com/MachineDotDev/nat-zero/compare/v0.5.4...v0.5.5) (2026-09-13)


### Bug Fixes

* bump the go-lambda group across 1 directory with 5 updates ([#70](https://github.com/MachineDotDev/nat-zero/issues/70)) ([e52142d](https://github.com/MachineDotDev/nat-zero/commit/e52142d6f5c7a5060ea235cf505e5f97e840eec5))

## [0.5.4](https://github.com/MachineDotDev/nat-zero/compare/v0.5.3...v0.5.4) (2026-05-01)


### Bug Fixes

* use fix(deps) prefix for Lambda dependency bumps ([#54](https://github.com/MachineDotDev/nat-zero/issues/54)) ([f0c0ae1](https://github.com/MachineDotDev/nat-zero/commit/f0c0ae1f0ac1c8ebb0570db445d728eed911f5cb))

## [0.5.3](https://github.com/MachineDotDev/nat-zero/compare/v0.5.2...v0.5.3) (2026-05-01)


### Documentation

* add release version and license badges ([#46](https://github.com/MachineDotDev/nat-zero/issues/46)) ([3a9f614](https://github.com/MachineDotDev/nat-zero/commit/3a9f614ac20a750eec7bca3539f39c4f394b1e52))

## [0.5.2](https://github.com/MachineDotDev/nat-zero/compare/v0.5.1...v0.5.2) (2026-05-01)


### Documentation

* move security and workflows to repo root ([#44](https://github.com/MachineDotDev/nat-zero/issues/44)) ([21196e4](https://github.com/MachineDotDev/nat-zero/commit/21196e4cbdcd755bef4962d3f57afb48ffa0c9f7))

## [0.5.1](https://github.com/MachineDotDev/nat-zero/compare/v0.5.0...v0.5.1) (2026-05-01)


### Documentation

* migrate to artifact-based GitHub Pages deployment ([#42](https://github.com/MachineDotDev/nat-zero/issues/42)) ([15f0a3e](https://github.com/MachineDotDev/nat-zero/commit/15f0a3e9c8a19677e3e315de8f513f8f2f209a4b))

## [0.5.0](https://github.com/MachineDotDev/nat-zero/compare/v0.4.2...v0.5.0) (2026-04-29)


### Features

* expose configurable EBS IOPS and throughput, default to gp3 baseline ([#39](https://github.com/MachineDotDev/nat-zero/issues/39)) ([b6c75c9](https://github.com/MachineDotDev/nat-zero/commit/b6c75c953d330a60b564258ae891aa8dfac59569))

## [0.4.2](https://github.com/MachineDotDev/nat-zero/compare/v0.4.1...v0.4.2) (2026-04-22)


### Documentation

* document bot-authored PR gates and semantic-pr-title trigger ([#37](https://github.com/MachineDotDev/nat-zero/issues/37)) ([a6a5997](https://github.com/MachineDotDev/nat-zero/commit/a6a59974409b34b4e2cd23da8b9cf708b8c12855))
* document CI/CD architecture with workflow diagrams ([#32](https://github.com/MachineDotDev/nat-zero/issues/32)) ([ef8a81f](https://github.com/MachineDotDev/nat-zero/commit/ef8a81fec8dcec880be4161426fb8948dd15cbc0))

## [0.4.1](https://github.com/MachineDotDev/nat-zero/compare/v0.4.0...v0.4.1) (2026-03-09)


### Documentation

* clarify why nat-zero requires its own AMI ([#21](https://github.com/MachineDotDev/nat-zero/issues/21)) ([db4ee59](https://github.com/MachineDotDev/nat-zero/commit/db4ee597b181cb415a2b1408fd1dd5adbb6eaf08))

## [0.4.0](https://github.com/MachineDotDev/nat-zero/compare/v0.3.0...v0.4.0) (2026-03-09)


### Features

* build and promote nat-zero AMIs ([5775967](https://github.com/MachineDotDev/nat-zero/commit/577596767f8eabc33fbb1cfa58d644e5ff704602))

## [0.3.0](https://github.com/MachineDotDev/nat-zero/compare/v0.2.1...v0.3.0) (2026-03-03)


### Features

* configurable EBS root volume encryption ([#14](https://github.com/MachineDotDev/nat-zero/issues/14)) ([4663b8c](https://github.com/MachineDotDev/nat-zero/commit/4663b8cb1ec4d78271299bd7c08855de42e4de89))

## [0.2.1](https://github.com/MachineDotDev/nat-zero/compare/v0.2.0...v0.2.1) (2026-03-01)


### Bug Fixes

* rename docs/INDEX.md to index.md ([#13](https://github.com/MachineDotDev/nat-zero/issues/13)) ([e61284b](https://github.com/MachineDotDev/nat-zero/commit/e61284b12025f460768b4a6948263ab9bdc888fd))
* serve docs homepage at root URL ([#11](https://github.com/MachineDotDev/nat-zero/issues/11)) ([552f513](https://github.com/MachineDotDev/nat-zero/commit/552f51300be3edcd94d544e59fa2a5bfa66a7e3a))

## [0.2.0](https://github.com/MachineDotDev/nat-zero/compare/v0.1.1...v0.2.0) (2026-03-01)


### Features

* add secret detection hooks and custom domain ([#9](https://github.com/MachineDotDev/nat-zero/issues/9)) ([06e3b15](https://github.com/MachineDotDev/nat-zero/commit/06e3b15cdf1ff3d408f55a4e083504db6499e3a8))


### Bug Fixes

* update otel/sdk to fix PATH hijacking vulnerability ([#10](https://github.com/MachineDotDev/nat-zero/issues/10)) ([e04daca](https://github.com/MachineDotDev/nat-zero/commit/e04daca2b1b2adb3a19d6f2e0227df66037df410))


### Documentation

* note EC2 events as only supported event source ([#7](https://github.com/MachineDotDev/nat-zero/issues/7)) ([75f1333](https://github.com/MachineDotDev/nat-zero/commit/75f1333018b5649442572305b5776abe62c60648))

## [0.1.1](https://github.com/MachineDotDev/nat-zero/compare/v0.1.0...v0.1.1) (2026-02-26)


### Documentation

* clarify getPublicENI function purpose ([#4](https://github.com/MachineDotDev/nat-zero/issues/4)) ([d058d63](https://github.com/MachineDotDev/nat-zero/commit/d058d633939031c6536cf97d6ca8ed3e6d4b2c53))

## 0.1.0 (2026-02-26)


### Features

* scale-to-zero NAT instances for AWS ([#1](https://github.com/MachineDotDev/nat-zero/issues/1)) ([a4d1ab7](https://github.com/MachineDotDev/nat-zero/commit/a4d1ab71aea3be615360d38372363d248e0d45e6))


### Bug Fixes

* sync integration test workflow (label trigger) ([60d53ea](https://github.com/MachineDotDev/nat-zero/commit/60d53ea2bf9891fb363269e18299105c59a5c391))
* sync integration test workflow with PR trigger ([cd00dbd](https://github.com/MachineDotDev/nat-zero/commit/cd00dbd7bbe469cebaf39351dd3dd37df177f7da))
