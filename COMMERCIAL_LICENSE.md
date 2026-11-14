# 商业授权（Commercial License）

本项目采用**双轨授权**模式：

- **开源授权**：GNU Affero General Public License v3.0 或更高版本（AGPL-3.0-or-later），见根目录 [LICENSE](LICENSE)。
- **商业授权**：面向需要在闭源或受限条件下部署、修改、二次开发本系统的企业用户，由项目方单独授予。

## 为什么需要商业授权

AGPL-3.0 要求：任何通过计算机网络向用户提供服务（SaaS / 云服务）的部署方，即使不分发软件副本，也必须向使用者提供对应的完整源码（第 13 条 Remote Network Interaction）。

如果您的业务模式无法满足上述义务（例如需要将系统闭源交付、嵌入自有闭源产品，或不希望公开定制修改），则需要获得商业授权。

## 商业授权包含

- 允许闭源部署、修改、二次开发，无需公开修改后的源码。
- 允许将系统嵌入您的产品或解决方案中交付。
- 不限制接入的用户规模、站点数量与服务实例数量（以授权协议约定为准）。
- 可获得项目方的技术支持与安全更新协助（可选服务，以合同约定为准）。

## 如何获取

- 通过 GitHub Issues 联系项目方：<https://github.com/HaoSehu/caiwu/issues>
- 说明您的使用场景（部署形态、用户规模、是否需要技术支持）。

项目方会在收到需求后提供授权协议草案与报价。

## 与开源授权的关系

商业授权与开源授权**互不冲突**：

- 开源自用、自部署并遵守 AGPL 义务的，无需商业授权。
- 商业授权仅授予「免除 AGPL 第 13 条网络交互开源义务」的特权，不改变您对第三方组件的既有义务。
- 前端 `frontend-user-v4-console` 中沿用的 [TDesign Vue Next Starter](https://github.com/Tencent/tdesign-vue-next-starter) 代码继续遵循 MIT 许可，不随本项目许可变更。
- 前端 `frontend-admin-v4` 以官方 [Arco Design Pro for Vue](https://github.com/arco-design/arco-design-pro-vue) 脚手架（MIT）为底座重建，其脚手架部分继续遵循 MIT 许可；业务代码为本项目原创。
