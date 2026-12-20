# 第三方组件与重新构建

Octopus 使用 AxonHub 的 `github.com/looplj/axonhub/llm` 库处理协议。
锁定版本为 `v0.0.0-20261216044736-cd252cae9fdc`，版权归 AxonHub 贡献者所有，
该库及其使用适用 LGPL-3.0；本项目未修改库源码。

- 上游及对应源码：[looplj/axonhub，提交 cd252cae9fdc](https://github.com/looplj/axonhub/tree/cd252cae9fdc/llm)。
- 许可证全文：[LGPL-3.0](licenses/LGPL-3.0.txt) 与其引用的 [GPL-3.0](licenses/GPL-3.0.txt)。
- Octopus 自有代码继续遵循根目录 [LICENSE](LICENSE) 的 AGPL-3.0。
- 历史派生代码的 MIT 声明保留在 `internal/transformer/NOTICE`，它不代表当前 AxonHub 库的许可证。

日志客户端图标保存在 `web/public/client-icons/`。客户端目录、UA 识别规则、通用立方体图标和
OpenViking 以外的图标参考 Magpie 提交 `2784c0d4a6d80bdb2c8b43bc3c47e5d9f7d6f5d5`，
版权归 yetone 与相应图标作者所有，Magpie 仓库按 MIT 许可证提供这些文件。
来源与许可证见 [Magpie 对应源码](https://github.com/yetone/magpie/tree/2784c0d4a6d80bdb2c8b43bc3c47e5d9f7d6f5d5)
和 [Magpie MIT 许可证全文](licenses/MAGPIE-MIT.txt)。
隐私脱敏引擎（`internal/redact/`）的占位符格式、规则体系、JSON 遍历策略与流式还原机制同样参考
[yetone/magpie](https://github.com/yetone/magpie) 的 MIT 许可设计并以纯 Go 重新实现。
`reasonix-color.svg` 另含 Reasonix Contributors 的 2026 年 MIT 版权与许可声明，完整声明保留在 SVG 内。

`openviking.png` 取自 OpenViking 官方仓库的 `docs/images/ov-logo-icon.png`，
对应提交 `ee7a8b749c9df08d40d2753efed0e7c2102ba4f1`，该仓库按 AGPL-3.0 提供。
来源与许可证见 [OpenViking 图标](https://github.com/volcengine/OpenViking/blob/ee7a8b749c9df08d40d2753efed0e7c2102ba4f1/docs/images/ov-logo-icon.png)
和 [OpenViking AGPL-3.0 许可证全文](licenses/OPENVIKING-AGPL-3.0.txt)。

构建工作流为二进制和镜像附带 `octopus-source.tar.gz`，包含对应 Octopus 源码、
嵌入的前端文件、Go vendor 依赖及构建工具链版本。
镜像内文件位于 `/usr/share/doc/octopus/`。源包通过
`bash scripts/package-source.sh` 从已提交的干净 checkout 生成，不包括运行数据或密钥。

解包后，使用 `BUILD_TOOLCHAIN.txt` 记录的 Go 版本（至少 1.27.5）重新构建：

```sh
CGO_ENABLED=0 go build -mod=vendor -tags=jsoniter -o octopus .
```

可以修改 `vendor/github.com/looplj/axonhub/llm/` 下的库源码，再执行相同命令重新链接。
如需更换完整库版本，也可以修改 `go.mod` 并重新生成 vendor。
本项目不限制为修改该库或调试这些修改所需的逆向工程。
源码包中的 `SOURCE_REVISION.txt` 标识对应提交；镜像构建参数与前端构建方法见
`.github/workflows/publish-image.yml`。重新构建后可替换原可执行文件并使用原配置启动，
无需厂商签名或解锁步骤。
