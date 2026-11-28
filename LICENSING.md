# 许可与商业授权 / Licensing

AIOps 采用**双许可**：本仓库以 AGPL-3.0 开源，同时由思锐云（SREYUN）另行提供商业版与商业授权。
选哪一种，取决于**你打算怎么用**，而不是你用到了哪些功能。

## 开源版（本仓库）：AGPL-3.0，永久免费

- **已开源的功能永久免费**：主机数不限，没有功能阉割，没有试用期。
- 本仓库**不包含任何授权校验代码**，不需要授权文件，也不会因为授权限制任何功能。
- 自己公司内部部署、二次开发后自用，都适用 AGPL-3.0，免费。

AGPL-3.0 与 GPL 的关键差别是第 13 条：如果你修改了本软件，并通过**网络**让别人使用
（SaaS、多租户平台、对外的监控服务），就必须向这些使用者提供修改后的完整源码。
仅部署在自己公司内网给自己人用，不触发这一条。完整条款见 [LICENSE](LICENSE)，以英文原文为准；
本页只是通俗说明，不构成法律意见。

## 什么时候需要商业授权

| 你的用法 | 适用许可 |
|---|---|
| 自己公司内部部署、自己用（改或不改） | AGPL-3.0，免费 |
| 改造后分发给第三方（含随硬件 / 一体机交付），且不愿开放修改 | 商业授权 |
| 作为 SaaS / 云服务对外提供，且不愿按 §13 提供源码 | 商业授权 |
| 集成进自己的闭源产品转售、OEM / 白标 | 商业授权 |
| 需要商业版功能、实施交付与原厂支持 | 商业授权 |

一句话：**自用随便，闭源商用要授权。**

商业版由思锐云单独发行（不在本仓库中），包含闭源使用与分发豁免、仅随商业版分发的功能、
Ed25519 离线授权文件（不联网回调）以及实施与售后服务，具体以合同为准。

## 第三方组件

`vendor/` 下的依赖遵循各自的许可证；Android / HarmonyOS 客户端为独立分发包，许可另行说明。

## 联系

商业授权、报价、POC 与实施：

- 官网：<https://www.sreyun.com>
- GitHub Issue：<https://github.com/sreyun/openaiops/issues>（标题带 `[商业授权]`）

---

## English summary

This repository is licensed under **AGPL-3.0**. Every feature that is open source here stays free forever — no host limits, no feature gating, and no license checks in this codebase. A separate commercial edition and commercial license from SREYUN cover closed-source distribution or embedding, offering a modified version as a network service without publishing the changes (AGPL §13), OEM / white-label use, commercial-only features, and vendor support. Contact us via <https://www.sreyun.com> or a GitHub issue titled `[商业授权]`.
