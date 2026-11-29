# mcp-foyer 使用指南

mcp-foyer 是一个 MCP 聚合端点：它连上若干个上游 MCP 服务器，把它们的工具与资源
合并成**一个** MCP 端点对外提供。客户端只需要配置一次，之后增删上游都不用
再动客户端。

## 目录

- [启动](#启动)
- [把客户端接上来](#把客户端接上来)
- [添加上游服务器](#添加上游服务器)
- [自带的系统工具](#自带的系统工具)
- [会话模式](#会话模式)
- [文件放在哪](#文件放在哪)
- [命令速查](#命令速查)

## 启动

```
mcp-foyer serve
```

不带子命令的 `mcp-foyer` 与 `mcp-foyer serve` 等价。默认监听 `127.0.0.1:7788`，
一个端口同时提供三样东西：

| 路径   | 用途                                  |
| ------ | ------------------------------------- |
| `/mcp` | 聚合后的 MCP 端点，客户端连这里        |
| `/api` | 管理 API，Web 界面与 CLI 用它          |
| `/`    | Web 界面（构建时嵌入的话）             |

首次启动不需要配置文件，它会以默认值运行；等你配置了第一台服务器才会写出
`config.yaml`。

只想换一次地址，不动配置文件：

```
mcp-foyer serve --port 9000
```

`--host` / `--port` 压过 `listen.host` / `listen.port`，**只影响本次运行**。
`--port 0` 表示向操作系统要一个空闲端口，实际端口在启动输出里报出。
`--host` 设成回环之外的地址，等于把管理 API 也一起暴露出去——它能改变哪些命令
会被当作子进程执行，所以那应当是一个明确的决定。

改配置前可以先离线检查一遍，这一步不需要 mcp-foyer 在跑：

```
mcp-foyer config validate
```

## 把客户端接上来

mcp-foyer 对外说的是 **streamable HTTP**。以 Claude Code 为例：

```
claude mcp add --transport http mcp-foyer http://127.0.0.1:7788/mcp
```

要验证连接 `/mcp` 的 Agent，将环境变量 `MCP_FOYER_AUTH_FILE` 指向私有 JSON 文件，
在其中的 `agents` 对象中为每个 Agent 设置独立的随机令牌。Agent 的每个 MCP 请求
都需要携带自己的 `Authorization: Bearer <令牌>` 请求头。修改文件后重启网关生效。

其他客户端如果只认 JSON 配置，写成这样：

```json
{
  "mcpServers": {
    "mcp-foyer": {
      "type": "http",
      "url": "http://127.0.0.1:7788/mcp"
    }
  }
}
```

上游服务器的工具会以 `服务器名_工具名` 的形式暴露出来（例如 `files_read`），
所以两台服务器各有一个 `read` 也不会撞名。

**但默认一个上游工具都不暴露。** 客户端一开始只看到 mcp-foyer 自己的四个系统工具，
上游工具要在配置里逐个点名（`mcpServers.<名字>.exposedTools`，Web 界面的工具页
每个工具有一个开关）才会进入 `tools/list`。

这是有意的：上游的 schema 很占地方，一台服务器十几个工具、每个十几个参数，
全塞进每个客户端的上下文就是纯浪费。**没暴露不等于用不了**——模型可以用
`search_tools` 找、`get_tool_details` 取 schema、`call_tool` 调，需要时才付这份 token。
把常用的几个暴露出来、其余留给按需检索，是 mcp-foyer 想要的用法。

想看有哪些还没暴露：

```
mcp-foyer tools list --all
```

## 禁用单个工具

工具页和服务器详情页提供「禁用工具」按钮。禁用后，模型无法搜索、查看详情或调用
这个工具，工具数量也不再包含它。Web 界面保留工具记录并标记「已禁用」，方便重新启用；
Web 和 CLI 的调用同样会被拒绝。

禁用写入 `mcpServers.<名字>.disabledTools`，同时取消该工具的暴露配置。
重新启用后可以按需发现和调用，暴露状态保持关闭。切换禁用状态不会重连服务器。
`mcp-foyer tools list --all` 会显示禁用记录，并标记 `disabled`。

## 添加上游服务器

HTTP 上游需要登录时，在控制台选择 OAuth 自动注册，保存服务器后打开详情页，
点击“登录并授权”。提供方要求预先注册应用时，选择“使用已有客户端”，
填写授权服务器标识、客户端 ID 以及提供方要求的密钥，并在提供方登记表单显示的回调地址。
通过公网或局域网 HTTP 地址访问控制台时，在新标签页完成上游授权，将地址栏中的完整回调地址粘贴回原标签页，
点击“提交授权结果”。即使回调页面无法打开，也可以复制地址。HTTPS 和本机回环地址默认支持自动返回。
网关保存每个上游的授权，所有接入的 Agent 共用该账号获准使用的工具。

上游只有两种，对应配置里 `transport` 的两个取值：

| `transport`       | 含义                                     |
| ----------------- | ---------------------------------------- |
| `stdio`           | 由 mcp-foyer 拉起一个子进程，走它的标准输入输出 |
| `streamable-http` | 连接一个已经跑在别处的服务                 |

拉起子进程的写法——命令放在 `--` 之后，这样它自己的参数不会被 mcp-foyer 抢走：

```
mcp-foyer servers add files -- npx -y @modelcontextprotocol/server-filesystem /tmp
```

连接已有服务的写法：

```
mcp-foyer servers add remote --url https://example.com/mcp \
  --header "Authorization=Bearer <token>"
```

两种写法都不用写 `--transport`：给了命令就是 `stdio`，给了 `--url` 就是
`streamable-http`。

常用选项：

| 选项            | 说明                                     |
| --------------- | ---------------------------------------- |
| `--env K=V`     | 子进程的环境变量，可重复                  |
| `--header K=V`  | HTTP 请求头，可重复                       |
| `--proxy URL`   | 走 HTTP 代理连接                          |
| `--timeout 30s` | 单次请求超时                              |
| `--disabled`    | 只写进配置，先不连                        |
| `--from-file f` | 从一份 YAML 片段读取完整定义              |

命令会等它连上再返回，所以启动失败当场就能看到，不用事后去翻。

改完之后：

```
mcp-foyer servers list
```

启动时没连上的服务器不会一直停在失败里：它和掉线一样，会按退避自动重连，直到
连上为止。主动断开的不会——想让它回来，再连一次。

## 自带的系统工具

mcp-foyer 提供四个系统工具，按需发现上游能力。默认的 `tools/list` 只包含这四个，
配置 `exposedTools` 后还会包含被选中的上游工具。

| 工具 | 用途 |
| --- | --- |
| `list_servers` | 查看配置的服务器：描述、连接状态、工具与资源数量、失败原因 |
| `search_tools` | 按关键词搜索，或指定服务器分页浏览；可同时取得完整输入 schema |
| `get_tool_details` | 查看一个已知工具的完整输入 schema、title 与 annotations |
| `call_tool` | 按 `server` + `tool` 调用上游，`args` 放业务参数；转发前按 schema 校验 |

已知目标时直接搜索；已知服务器、工具和参数时直接调用，无需重复发现：

```text
search_tools(query="read file 读取文件", includeSchema=true, limit=2)
call_tool(server="files", tool="read", args={"path":"/tmp/example.txt"})
```

如果搜索时没有取 schema，可以再用 `get_tool_details(server="files", tool="read")`
补取。已暴露的工具也能直接按 `files_read` 这样的名字调用。
**未暴露的工具照样能被搜索、查看详情和调用。**

`search_tools` 的参数：

- `query`、`server` 至少提供一个非空值。只填 `server` 就是浏览该服务器。
- `query` 匹配工具名、工具描述、服务器名、握手名称、服务器描述，以及工具的参数名
  和参数描述（`dryRun` 能找到 `edit_file`）。名字按 `_`、`-` 和驼峰拆词，英文词
  还原为词干（`searching`、`deleted` 这类词形也能命中），`readFile` 和 `readfile`
  都能找到 `read_file` 且只落到它上面；中文按
  相邻两字匹配，`查询天气` 能找到「查询指定城市的天气」。多个词命中任意一个即
  入选，越少见的词权重越高，命中名字比命中描述权重高，参数权重最低；未命中的
  词列在 `unmatched`。`the`、`what`、`my` 这类虚词不参与匹配和计分，除非它们
  出现在工具名或服务器名里；整句都是虚词时结果为空，并把它们列进
  `unmatched`。查询要用目录所用的语言，目录可能中英混合，不确定时两种
  语言的词都写上。`query` 里有一个词与某台可用服务器的名字相同（忽略大小写，
  `my-git` 和 `mygit` 算同一个名字）时，这次搜索只搜那台，返回的 `server` 是收窄
  后的名字；点到两台以上、点的那台没连上，或显式传了 `server` 时都不收窄。
- `query` 描述工具能做什么。要处理的具体对象（仓库、人名、文件名）没有工具以它
  命名，应当写进 `call_tool` 的 `args`。查 `deepseek-harness` 只会得到空结果；
  查 `ask question about a github repository`，再把仓库名作为参数传给命中的工具。
- `limit` 默认 **5**，范围 **1–20**。显式传 0、负数或大于 20 会报错。
- 省略 `includeSchema` 时，每页前两个结果附带完整输入 schema、title 和 annotations，
  其余结果返回摘要。设为 `true` 可展开整页，设为 `false` 可只取摘要。
- 返回 `nextCursor` 表示还有下一页。保持 `query` 和 `server`，把它作为 `cursor`
  传回；可以改变 `limit` 和 `includeSchema`。

翻页检查本次查询的结果集合及顺序。无关服务器的变化不会让游标失效；若匹配结果
增减或重新排序，会要求从第一页重查。只改 schema 而顺序不变时，下一页读到最新详情。

搜索结果和工具详情都用 `server` + `tool` 标识工具；`exposed` 是可直接调用的
对外名，未暴露时为空。结果按 `score` 排序；`matched` 是命中的查询词数，只供参考。
每条命中还带 `requiredArgs`，列出该工具的必填参数名；没有必填或读不出 schema 时省略。
跨服务器搜索会把命中摊开在多台服务器上，每台最多两条（命中只来自一台时不受限），
想看一台的全部工具就用 `server` 浏览。
跨服务器搜索时，休眠服务器的工具仍可搜索。不可用的服务器会列在 `unavailable` 里（名字与状态，最多五条，
其余用 `unavailableMore` 计数）；原因不重复，`list_servers` 和单台浏览都会给出，
一切正常时该字段不出现。

mcp-foyer 自己的工具直接调用。要查看它们，用 `server="mcp-foyer"`：

```text
search_tools(server="mcp-foyer")
get_tool_details(server="mcp-foyer", tool="call_tool")
```

`call_tool` 只转发到配置中的上游，不调用 mcp-foyer 自己的系统工具。上游工具即使也叫
`search_tools` 或 `call_tool`，照样按指定的上游服务器转发。

`call_tool` 在转发前会把 `args` 对照该工具缓存的输入 schema 校验一遍：缺
required 字段、类型不对，会在 mcp-foyer 这里以可读的错误返回，不走一趟上游。它判断
不了的情况一律放行，由上游裁决：缓存里还没有这个工具（列表变更通知可能滞后）、
schema 解析不了、schema 声明了校验器不支持的版本。

这几件事简单的客户端未必看得到：`initialize.instructions`、资源。所以四个工具
的 description 各自把规则说全。`list_servers` 只报数量不报工具名，上百台服务器时
概览不能变成目录；看一台服务器有什么，用 `search_tools(server="名字")`。

资源 `foyer://guide` 是本文；`foyer://servers/{名字}` 返回服务器的状态、描述及全部
工具的「名字 → 描述」映射。不需要参数 schema 时，一次读取就能了解一台服务器。

这四个工具在 CLI 和 Web 中单独成组，也可以直接调用：

```text
mcp-foyer tools show search_tools
mcp-foyer tools call list_servers
mcp-foyer tools call search_tools --arg server=files --arg includeSchema=true --arg limit=2
```

服务器描述可在 Web 或配置文件中编辑。

## 会话模式

- **stateful**（默认）：每个客户端一个会话，支持服务端推送，工具列表变化会
  主动通知客户端。
- **stateless**：每个请求独立处理，`GET` 与 `DELETE` 被拒绝，没有通知。

选择顺序是：客户端请求头 `X-MCP-Session-Mode` > 配置里按 User-Agent 匹配的
`gateway.sessionModeRules` > `gateway.defaultSessionMode`。

**一条注意事项**：`gateway.keepAlive` 开启时，mcp-foyer 会周期性地向客户端发 MCP
`ping`。这要求客户端维持那条可选的 SSE 长连接（`GET /mcp`）。绝大多数客户端
——包括 Claude Code——默认就会维持它。若你的客户端明确关掉了这条流，请把
`gateway.keepAlive` 设为 `0`，否则它的会话会被判定为失联而关闭。

## 文件放在哪

所有东西都在**数据目录**里，默认是当前工作目录下的 `./data`：

```
data/
  config.yaml       配置
  logs/mcp-foyer.log   日志
  usage.json        工具使用计数（模型搜到、调用了哪些工具）
  embeddings.bin    嵌入模型的向量索引（开启后生成）
  oauth/            网关保存的上游 OAuth 凭据
```

改用别处：`--data-dir /path` 或环境变量 `MCP_FOYER_DATA_DIR`。
只想换配置文件：`--config /path/to/config.yaml`。

想确认到底读了哪些路径：

```
mcp-foyer check
```

## 命令速查

```
mcp-foyer serve                        启动服务（不带子命令时的默认动作）
mcp-foyer serve --host H --port N      换一次监听地址，不写回配置文件
mcp-foyer check                        校验配置并报告各项路径，不监听端口
mcp-foyer config validate [file]       离线检查配置，一次报出全部问题

mcp-foyer servers list [--verbose]     列出服务器与各自状态
mcp-foyer servers add <name> ...       添加服务器
mcp-foyer status                       运行中实例的概况：连上了几台、在提供什么、谁连着
mcp-foyer status --health-only         查询网关健康状态

mcp-foyer tools list [--search 词]     列出/搜索 mcp-foyer 提供的工具
mcp-foyer tools list --all             连没暴露的一起列，并标出各自的对外名字
mcp-foyer tools show <工具>            看一个工具的完整说明与输入 schema
mcp-foyer tools call <工具> --arg k=v  调用一个工具

mcp-foyer ui [--print]                 用浏览器打开 Web 界面
mcp-foyer guide                        输出本文档
mcp-foyer version                      输出版本
```

以 `servers`、`tools` 开头的命令，以及 `mcp-foyer status` 与 `mcp-foyer ui`，
都是**运行中实例的客户端**——它们通过管理 API 询问那个实例，因为只有它知道自己
实际连上了哪些上游。默认从配置里的 `listen` 取地址，也可以用
`--address host:port` 指定。通过 HTTPS 反向代理访问远程网关时，可以传入
`--address https://foyer.example.com`。
