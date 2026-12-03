# Windows 自签名预览

此分支使用项目专用的自签名 Authenticode 身份。完整安装器、应用主程序、内置 Tailscale 转发程序及 NSIS 卸载程序均需要签名；CI 同时检查 ZIP 内的程序与实际安装后的文件。

- 发布者：`CN=hw20201 XMCL Tailscale Preview`
- 算法：RSA 3072 / SHA-256，EKU 为 Code Signing。
- 有效期：2026-12-03 15:30:19 UTC 至 2029-12-02 15:30:19 UTC。
- 公钥证书：[windows-preview.cer](windows-preview.cer)
- 证书 SHA-256：`F7A07ABDC0AAA46BCDEF0CAE5ED431E751EE78014AF7DD99B10B6314021DC144`
- Windows 证书指纹（SHA-1 标识）：`CEBE5F4F2F00472DD7B6B8B6A99D63D88B0E012D`

自签名能验证发布者身份的一致性和文件完整性，但 Windows 不会自动信任这张证书，SmartScreen 也可能继续提示。当前身份不具有公有 CA 信任，不能把 CI 临时信任后的 `Valid` 解读成任意电脑开箱即信任。

## 下载与使用

从私有仓库相应的自签名预览 Release 下载 `*-selfsigned-setup.exe`，或下载 `*-selfsigned.zip` 使用便携版。Release 同时提供公钥证书、`SHA256SUMS` 和实际签名验证记录。旧的未签名预览保持可用。

若愿意在自己的 Windows 账户中信任此项目，请先独立核对上面的证书指纹，再执行以下可选步骤。导入证书会使该账户信任由此私钥签署的程序；安装器不会自动修改你的证书存储。

```powershell
$certificate = '.\XMCL-Tailscale-Preview-SelfSigned.cer'
$expected = 'F7A07ABDC0AAA46BCDEF0CAE5ED431E751EE78014AF7DD99B10B6314021DC144'
if ((Get-FileHash $certificate -Algorithm SHA256).Hash -ne $expected) { throw '证书指纹不匹配' }
Import-Certificate -FilePath $certificate -CertStoreLocation Cert:\CurrentUser\Root
Get-AuthenticodeSignature '.\xmcl-tailscale-0.74.0-windows-x64-selfsigned-setup.exe' |
  Format-List Status, StatusMessage, SignerCertificate, TimeStamperCertificate
```

确认 `SignerCertificate` 的发布者和指纹后再安装。当前用户信任不等于系统范围信任；另一管理员账户、企业策略或 SmartScreen 仍可能提示。此包是每用户安装，不要求关闭 Defender、SmartScreen 或 UAC。

## 构建与维护

专用工作流为 `.github/workflows/private-windows-selfsigned.yml`，只在私有仓库的 `signing/windows-selfsigned-*` 分支或手动触发。签名凭据使用该私有仓库的加密 Secrets：

- `XMCL_WINDOWS_PFX_BASE64`：带加密私钥的 PFX，Base64 编码。
- `XMCL_WINDOWS_PFX_PASSWORD`：PFX 密码。
- 仓库变量 `XMCL_WINDOWS_CERT_SHA256`：上述公开指纹。

PFX 与密码不会提交到 Git，也不会出现在 Release 或构建附件中。项目私钥应另行安全备份；GitHub Secrets 无法取回明文。已有证书应跨后续版本沿用，轮换证书需要重新分发公钥与明确说明。

构建使用 SHA-256 Authenticode 和 RFC 3161 时间戳。`forceCodeSigning` 禁止悄悄退回未签名包，新增于 `afterPack` 的转发程序单独调用同一签名器。CI 在临时 runner 中检查签名及时间戳、公钥指纹、实际静默安装、卸载程序签名，并将可执行段篡改副本确认判为 `HashMismatch`。runner 仅为验证临时导入公钥，验证后移除；私钥文件也在 `always()` 清理步骤删除。

验证结果只证明这些安装包的签名、完整性和安装结果，不代表已完成真实 Tailscale 账户认证或 Minecraft 联机延迟测试。
