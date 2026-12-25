# 快传收件箱（fn-upload）

一个为飞牛 fnOS 打造的匿名文件收件箱：浏览器打开 `http://NAS_IP:8756` 即可上传文件，**无需注册、登录或账号密码**。页面实时显示上传者的 IP 归属地（只显示地区，不显示 IP）与最近上传的文件名，适合放在局域网或公网，作为临时收文件入口。

- 应用包名：`cn.upload.inbox`
- 支持架构：x86_64（`platform=x86`，Linux amd64）
- 当前版本：`1.0.1`
- 默认端口：`8756`
- 后端：Go 标准库单二进制，前端单文件内嵌（`go:embed`），无任何运行时依赖

## 功能

- 点击选择 / 拖拽上传，支持多文件、并发上传、进度条
- 重名文件自动改名为 `文件名 (1).扩展名`，不覆盖已有文件
- 上传者归属地：
  - 优先调用免费在线接口 `api.vore.top`（支持 IPv4/IPv6），失败时回退百度 `opendata.baidu.com`（仅 IPv4）
  - 内网地址直接显示「局域网」；结果内存缓存 12 小时
  - 只展示地区文本，**页面不显示 IP，服务端也不持久化访客 IP**
- 「最近上传」列表最多保留 **10** 条（文件名、大小、时间、地区标签），可在后台一键清空
- 上传目录可在「运行设置」中配置，支持配置热更新（保存后约 2 秒生效，无需重启）
- 上传目录不可写时，页面顶部红字提示具体路径与授权方法
- 纯 HTTP 页面，适配手机浏览器

## 安装

1. 在 [Releases](../../releases) 下载 `cn.upload.inbox.fpk`
2. 打开飞牛 **应用中心 → 手动安装**，选择该 fpk
3. 安装向导可直接留空上传目录（使用应用自带共享目录），或填写绝对路径，如 `/vol1/1000/upload`
4. 安装完成后访问 `http://NAS_IP:8756`

> 应用以专用 package 用户 `cnupload` 运行。默认共享目录为 `/vol1/@appshare/upload`，可在 **文件管理 → 应用文件** 中直接查看，开箱即可写入。

### 指定自己的文件夹（如 `/vol1/1000/upload`）

飞牛的个人目录按用户 UID 区分（admin 为 `1000`），package 应用默认无权访问，需要授权一次：

1. **应用设置 → 可访问文件 → `+ 添加`**，选择目标文件夹并授予**读写**权限
2. 在 **运行设置 → 上传目录** 填写该文件夹的绝对路径并保存
3. 保存后刷新上传页即可；未授权时页面会提示目录不可写

## 后台设置

应用详情 → **运行设置**：

| 设置项 | 说明 |
| --- | --- |
| 上传目录 | 绝对路径；留空使用应用共享目录（`/vol1/@appshare/upload`） |
| 服务端口 | 默认 `8756`，修改后需重启应用 |
| 显示最近上传文件名 | 开关；关闭后页面只保留上传区与归属地 |
| 清空上传信息 | 一次性开关：保存后删除最近上传记录（不删除已上传的文件），下次打开自动恢复关闭 |

## 数据与日志位置

- 应用数据目录：`/vol1/@appdata/cn.upload.inbox/`
  - `config.json`：运行配置（由向导回调写入）
  - `settings`：脚本侧设置
  - `recent.json`：最近上传记录（最多 10 条）
  - `fn-upload.log`：运行日志，排查「设置未生效 / 目录不可写」时先看这里
- 共享目录：`/vol1/@appshare/upload`（`TRIM_DATA_SHARE_PATHS` 指向，文件管理 → 应用文件可见）

## 隐私说明

- 归属地查询会把访客的公网 IP 发送给 `api.vore.top` / `opendata.baidu.com` 以解析地区；NAS 需要能访问外网，内网访问不发起查询
- 服务端仅在内存缓存「IP → 地区文本」12 小时，不记录 IP 地址
- `recent.json` 只保存文件名、大小、时间与归属地文本；「清空上传信息」会删除该文件
- 上传的文件仅保存在你配置的目录中，应用不提供下载、删除或预览接口

## 从源码构建

依赖：Go 1.21+、[fnpack](https://developer.fnnas.com)（飞牛官方打包工具，加入 `PATH` 或通过 `FNPACK` 环境变量指定）。

Windows PowerShell：

```powershell
.\build.ps1
```

Linux / macOS：

```bash
./build.sh
```

产物为根目录的 `cn.upload.inbox.fpk`（x86_64）。脚本会先交叉编译 `linux/amd64` 二进制到 `fpk-src/app/bin/fn-upload`，再调用 fnpack 打包，并运行 `scripts/verify_fpk.py` 做结构校验。

仅本地运行服务（不打包）：

```bash
cd src
go run . -data /tmp/fn-upload-data
# 浏览器打开 http://127.0.0.1:8756
```

## 目录结构

```
.
├── src/                  # Go 源码与内嵌前端
│   ├── main.go           # HTTP 服务、上传、配置热更新、最近记录
│   ├── geolocate.go      # 在线归属地查询（vore / 百度）
│   ├── go.mod
│   └── web/index.html    # 单文件上传页面（embed 进二进制）
├── fpk-src/              # fnOS fpk 包源
│   ├── manifest          # 应用清单
│   ├── cmd/              # 生命周期脚本（main / install / config 回调等）
│   ├── config/           # privilege（运行身份）、resource（data-share）
│   ├── wizard/           # 安装向导与运行设置向导
│   ├── app/bin/          # 编译产物（build 脚本生成，不入库）
│   ├── ICON.PNG
│   └── ICON_256.PNG
├── scripts/verify_fpk.py # fpk 结构校验
├── build.ps1 / build.sh  # 一键构建
└── .github/workflows/    # CI：编译、校验、冒烟测试
```

## HTTP 接口

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/info` | 归属地、最近记录、当前目录与可写状态、设置项 |
| POST | `/api/upload` | multipart/form-data，字段名 `file`，支持多文件 |

## 常见问题

**文件没有落到设置的目录？**
确认运行设置里是 `/` 开头的绝对路径，并已在「可访问文件」中对该目录授予**读写**权限。应用日志会打印 `收到 wizard_upload_dir=[...]`、`生效 upload_dir=[...]`，可据此判断飞牛是否把向导值传了进来。

**升级后设置页回显为空？**
package 权限下安装目录只读，`config_init` 无法重写向导文件做回显，属预期现象；不影响保存。实际生效目录以服务日志和上传成功提示为准。

**归属地显示「未知地区」？**
NAS 无法访问外网时在线接口不可用；内网访问始终显示「局域网」。

## 技术栈

Go 标准库（`net/http`、`embed`、`mime/multipart`）、原生 HTML/CSS/JS，无第三方 Go 依赖；飞牛 fpk 生命周期脚本为 Bash。

## License

[MIT](LICENSE)
