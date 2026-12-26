# 发布到 dl.ll.cd

proxyscene 正式发布默认同时包含 GitHub 和 `https://dl.ll.cd/proxyscene`，先完成 GitHub 检查和发布，再发布镜像。镜像保存 GitHub 已公开、稳定且不可变 Release 的原始资产，不重建程序，不改写安装器。发布端继续以 GitHub 验证版本身份和 SHA256；安装及默认自更新客户端信任镜像 HTTPS 和受控发布流程，无需访问 GitHub。镜像不提供独立发布者签名。

## 发布流程

1. 在 `main` 的目标提交准备 `docs/releases/<tag>.md`，确认 CI 通过、仓库已启用不可变发布、`PROXYSCENE_RELEASE_MIRROR_CONFIGURED=true`。从 `main` 启动 `Release`，输入新的稳定版本 `vMAJOR.MINOR.PATCH`。让工作流创建 tag。
2. 构建开始时，`scripts/release_preflight.py` 核对 GitHub Latest 为公开的不可变稳定版，tag 直接指向 commit。镜像 `latest.json` 的 `version`、`tag`、`base_url`、`commit`、`release_id`、`published_at` 必须与这一版本的预期身份完全一致。候选版本按三个整数比较，必须严格高于两端当前版本，且不能占用已有 tag 或 Release。任一端不可读或不一致都会阻止发布。
3. 只读构建任务执行测试和漏洞检查，在两个独立目录构建 amd64、arm64、386、armv7，逐字节比较并校验产物。隔离的 systemd 演练覆盖 v0.8.0、v0.9.2、v0.11.0、v0.12.3 升级及 v0.7.1 缺少历史配置时的安全拒绝。另用 v0.11.0 在隔离镜像中演练自更新。Actions 保留 `release-set` 和 `release-notes` 各 7 天。
4. 构建通过后，`mirror-preflight` 使用 `release-mirror` 环境核对固定的 SSH 主机密钥并以专用密钥认证。它不发送远程命令，不执行 `sync` 或 `promote`，不写入镜像。接着 `release-preflight` 再次执行第 2 步。
5. 仅 `publish` 有 `contents: write`。它复核 `main`、目标 tag 和 Release 是否可用、资产校验清单，创建草稿并上传资产和说明，最后公开并标记为 Latest。只读 `verify` 检查公开 tag、commit、稳定版和不可变状态、Latest、正文及全部资产的 GitHub 摘要、下载字节和 `checksums.txt`。
6. `verify` 成功后，`mirror-publish.yml` 才进入同步模式，独立从 GitHub 校验并下载完整的 11 项资产。专用 SSH 接收端执行 `proxyscene-mirror sync TAG`，由服务器自行从 GitHub 获取同一发布，在私有暂存目录校验并以不覆盖的原子重命名提交完整版本目录。另原子发布 `metadata/<tag>.json`，包含版本身份、说明、11 项资产的大小和 SHA256，格式为 `schema_version=1`。
7. 工作流匿名下载公开镜像的全部资产和元数据，逐字节核对。仅当该 tag 仍为 GitHub Latest 时，才调用 `proxyscene-mirror promote TAG`。接收端复核 GitHub Latest、本地资产、元数据和版本顺序，原子更新 `latest.json`。工作流再次从公网验收。默认安装入口和 `proxyscene update --check` 此时可发现新版本。

SSH 预检与实际同步都使用 `mirror-publish.yml`。预检使用独立的并发组，只证明主机身份和密钥认证有效。接收端能否访问 GitHub、磁盘是否足够及 HTTPS 服务是否正确仍需在正式同步时验证。自动同步和手动重试共用同一个部署并发组，服务器再以文件锁串行化实际写入。

## 一次性部署

在实际提供 `dl.ll.cd` 的服务器上单独配置 `psmirror` 账户。该账户无 sudo 权限、密码锁定；保留 `/bin/sh` 仅供 sshd 执行固定命令。不要复用 linux-temp-admin 的账号或密钥。

| 路径 | 属主与权限 | 用途 |
| --- | --- | --- |
| `/usr/local/libexec/proxyscene-mirror/` | root:root 0755 | 可信接收端代码目录 |
| 其中 `mirror-receiver.py`、`mirror_release.py`、`bootstrap-install.sh` | root:root 0644 | 来自经过测试的同一仓库提交 |
| `/www/wwwroot/dl.ll.cd/proxyscene/` | psmirror:www 0755 | 公开版本及 Latest 索引 |
| `/var/lib/proxyscene-mirror/` | psmirror:psmirror 0700 | 私有暂存、持久发布锁 |
| `/home/psmirror/.ssh/` | psmirror:psmirror 0700 | 专用公钥目录 |
| 其中 `authorized_keys` | psmirror:psmirror 0600 | 唯一受限部署公钥 |

`www` 应替换为站点实际使用的 Web 组。所有父目录由 root 拥有且不可由普通账号写入；代码目录不可由 psmirror 修改。公开目录与私有暂存目录必须位于同一文件系统，并支持 Linux `renameat2(RENAME_NOREPLACE)`。服务器需要 Python 3.10+、curl、OpenSSH，以及到 GitHub API 和公开 Release 资产的 HTTPS 访问。

公钥必须配置以下限制，替换末尾为本项目专用公钥：

```text
restrict,command="/usr/bin/python3 -I /usr/local/libexec/proxyscene-mirror/mirror-receiver.py" ssh-ed25519 <dedicated-proxyscene-public-key>
```

接收端只允许 `proxyscene-mirror sync TAG` 和 `proxyscene-mirror promote TAG`，不接受调用方自定义 URL、路径、文件内容或环境配置。私钥仅放在 GitHub Environment 的部署 Secret；服务器只保存公钥。主机指纹必须经现有可信 SSH 记录或独立管理通道核验，不能在发布时临时 `ssh-keyscan` 后直接信任。

先检查现存账号、目录和配置，禁止以初始化操作覆盖它们。部署脚本应明确核对 root 所有权、文件摘要、同文件系统及专用账户隔离，再把这两个 Python 文件作为同一版本安装；更新时先停用配置门禁，并避免新旧模块混用。

## Web 路由

将 [deploy/nginx/proxyscene.conf](../deploy/nginx/proxyscene.conf) 安装到 dl.ll.cd 现有 HTTPS server 的 include 目录。宝塔常用路径是 `/www/server/panel/vhost/nginx/extension/dl.ll.cd/proxyscene.conf`；须先核对实际站点 include、document root 与 nginx 可执行文件。

该文件只增加 `/proxyscene` 路由。固定 tag 资产和 `metadata/<tag>.json` 使用一年 immutable 缓存，根路径 `install.sh` 与 `latest.json` 禁止缓存。禁止符号链接、目录索引、隐藏文件、非白名单路径和写方法。先执行实际 nginx 的 `-t`，成功后才 reload。保持原站点 TLS 和证书配置。

根目录 `install.sh` 是固定引导入口，Nginx 精确 alias 到 `/usr/local/libexec/proxyscene-mirror/bootstrap-install.sh`（root:root 0644）；发布账号不能修改它。入口文件完整下载后才执行，客户端仅访问 dl.ll.cd。它不写入默认版本号，正常发版只通过 `latest.json` 切换版本；引导逻辑修改经过仓库 CI 后单独原子部署，禁止缓存。首次执行该入口意味着信任镜像域名及服务器。

`metadata/` 是独立的版本清单目录，保持公开版本目录和 GitHub Release 的 11 项原资产不变。升级接收端时先暂停镜像门禁，持有现有 `/var/lib/proxyscene-mirror/.deploy.lock` 的 flock（不能删除或重建锁文件），备份并原子替换相邻模块及引导脚本；释放部署锁后，以 `psmirror` 身份执行现有 Latest 的同 tag `sync`，补齐缺失清单。随后验证 Nginx 配置并 reload。已有版本内容和冲突清单不能覆盖；补齐并完成公开验证后恢复镜像门禁。引导入口支持 v0.11.0 起的安装器；旧版本仍可使用 README 的明确版本安装方式。

公开 `metadata/` 后，旧接收端的目录校验不再兼容新布局。需要撤回固定安装入口时，可以还原 Nginx 入口配置，但应保留新版接收端及其配套模块；不能回退到旧接收端或删除已公开元数据。

## GitHub 配置

使用独立 Environment `release-mirror`，只允许 main 部署。配置环境变量 `MIRROR_HOST`、`MIRROR_PORT`、`MIRROR_USER`；后者为本项目的 `psmirror`。配置环境 Secret `MIRROR_SSH_KEY`、`MIRROR_KNOWN_HOSTS`。按组织策略设置部署保护；不要借用其它项目的发布 Secret。

在首次启用正式发布前，先确保镜像已有与 GitHub Latest 一致的稳定索引。全新镜像可在接收端部署完毕后启用仓库变量，使用下文的 `Mirror release` 同步已有的、经核验的 GitHub Latest，再发起新的 `Release`。

全部部署配置就绪后，设置仓库级变量 `PROXYSCENE_RELEASE_MIRROR_CONFIGURED=true`。将其改为 false 或删除变量，会同时阻止新正式发布和手动镜像同步，不会只跳过镜像，也不会改动已有 GitHub Release 或镜像版本文件。镜像工作流只有 contents:read 权限，不执行待镜像 tag 内的代码，所有验证代码来自发起工作流的 main 提交。

## 验证与故障恢复

| 故障阶段 | 处理方式 |
| --- | --- |
| 两端 Latest 不一致或读取失败 | 核对 GitHub 的公开版本、实际 tag commit 和镜像索引，检查网络和缓存。如果前一次发布尚未同步，先核实 GitHub 验收结果并同步同一版本。不要手改 `latest.json`。 |
| SSH 预检失败 | 检查 `release-mirror` 的主机、端口、账号、主机密钥和专用部署密钥。此时工作流尚未公开 GitHub Release。 |
| GitHub 草稿或验证中断 | 先核对同名 tag、草稿、公开状态、目标提交和资产。如果已公开，保留原 Release，解决问题后重试只读验证。 |
| GitHub 已验证，镜像同步、提升或最终验收失败 | 保留不可变 Release 和镜像现有目录，检查工作流记录、接收端日志、磁盘和公开 HTTPS 响应。修复后以相同 tag 重试 `Mirror release`，再核对两端版本和用户看到的更新。 |

手动重试前将 `TAG` 设为已公开、已核验的目标 tag。该流程从 `main` 运行，使用同一部署环境，要求 `PROXYSCENE_RELEASE_MIRROR_CONFIGURED=true`。

```bash
gh workflow run 'Mirror release' --ref main -f tag="${TAG:?请先设置已发布的目标 tag}"
```

手动同步旧版本只归档资产，不会降低 Latest。已有版本和元数据仅接受内容完全一致的幂等重试。损坏的索引和冲突的元数据会阻止写入，需要保留证据并人工核查。若在 `promote` 之后才发生验收故障，客户端可能已看到新版，先读取实际的 `latest.json`。

可在本地运行以下离线测试。

```bash
python3 -B -m unittest discover -s scripts -p '*mirror*test.py' -v
python3 -I -B -m unittest discover -s scripts -p 'release_preflight_test.py' -v
sudo -- bash scripts/bootstrap-test.sh
sudo -- python3 -I -B scripts/bootstrap-install-test.py
```

以下命令独立验收当前稳定版本。将 `TAG` 设为已经核实的 GitHub Latest。输出目录和记录文件须不存在。检查归档版本时去掉 `--stable`。

```bash
python3 -I scripts/mirror_release.py prepare --tag "${TAG:?请先设置当前稳定版本}" \
  --directory /tmp/proxyscene-canonical --record /tmp/proxyscene-release.json
python3 -I scripts/mirror_release.py verify --tag "${TAG:?请先设置当前稳定版本}" \
  --directory /tmp/proxyscene-canonical --output /tmp/proxyscene-public --stable
```

验收结果写入 `<output>.result.json`，不混入 11 项资产目录。工作流将版本记录和可用的验收结果作为 `mirror-verification` 保留 14 天。

生产接入前运行隔离验收。它需要 Docker 权限、已存在的 Debian 13 镜像，以及容器访问 Debian 软件源和 GitHub；不会自动拉取镜像：

```bash
PROXYSCENE_MIRROR_CONTAINER_TEST=1 \
  PROXYSCENE_MIRROR_TEST_TAG="${TAG:?请先设置当前稳定版本}" \
  bash scripts/mirror-integration-test.sh
```

选择的 tag 必须仍是 GitHub Latest，以便验证 promotion。脚本在单个无宿主端口映射的临时容器中运行真实 SSH forced-command 和 Nginx；测试密钥、临时 TLS 信任和域名映射只存在于容器。它验收完整发布、幂等、并发锁、命令拒绝、原样 HTTPS 校验器及 Web 路由，保留无私钥的证据后清理容器。接收端中断和原子提交故障由 Python 测试注入验证。

普通单元测试及安装器夹具不操作宿主服务。公开镜像与已验证 GitHub bundle 字节相同并不替代目标机器上的真实应用或 Telegram 端到端测试。
