# Codex 集成指南

---

## 概览
AxonHub 可以作为 OpenAI 接口的直接替代方案，使 Codex 能够通过您自己的基础设施连接。本文将介绍配置方法，并说明如何结合 AxonHub 的模型配置文件功能实现灵活路由。

### 关键点
- AxonHub 支持多种 AI 协议/格式转换。你可以配置多个上游渠道（provider/channel），对外提供统一的 OpenAI 兼容接口，供 Codex 使用。
- 你可以开启 `server.trace.codex_trace_enabled`（使用 `Session_id`）或配置 `server.trace.extra_trace_headers` 将 Codex 同一次对话的请求聚合到同一条 Trace。

### 前置要求与 AxonHub 设置
- 开发机可以访问 AxonHub 实例。
- 拥有项目访问权限的 AxonHub API Key。
- 可以使用 Codex（OpenAI 兼容工具）。
- AxonHub 中已有一个 Codex 渠道。该渠道提供上游地址、凭据和 HTTP 传输配置。

配置 Codex 前，请在 AxonHub 的 **Codex 兼容**设置页中：

1. 开启兼容开关。
2. 选择用于原生模型目录的 Codex 渠道。
3. 点击渠道的**测试**按钮，确认其 `/models` 接口可访问。测试不会保存设置、启用渠道或修改渠道状态。

兼容开关默认关闭。保存开启的配置时必须选择一个现存 Codex 渠道。即使开关关闭，也可以执行目录测试；测试失败不会阻止保存。目录结果只会过滤为当前调用者可见的模型；这不等于允许手工指定该模型，推理请求仍由现有权限链路检查。

### 迁移到 GPT-6.3 Astra

选择上游已开放 `gpt-6.3-astra` 的 Responses 或 Codex 渠道，刷新模型并核对项目及密钥的可用范围。下方配置将新会话指定为 Astra。已有的渠道映射、测试模型、计费设置和历史会话保持原值，恢复旧线程时请核对模型。

- Codex 可用 `gpt-6.3-astra-fast`，公开 Responses 可设 `service_tier = "fast"`。对这款模型，网关把请求或渠道默认值中的 Ultrafast 转成 Fast，官方 Codex 出站使用 `priority`。请求和有序配置更新中的 `reasoning.mode = "pro"` 会移除。参见[官方迁移指南](https://developers.openai.com/api/docs/guides/latest-model?model=gpt-6.3-astra)。
- 固定推理强度支持 `low`、`medium`、`high`、`xhigh` 和 `max`。旧值 `none`、`minimal` 转为 `low`。使用[持久推理](https://developers.openai.com/api/docs/guides/persistent-reasoning)时，提供托管的 `clock` 工具并设置 `reasoning.experimental.persistent.deadline = "24h"`。网关会移除冲突的固定强度，默认不开启持久推理。
- 工具调用、[音频输入](https://developers.openai.com/api/docs/guides/audio-understanding)和[视频引用](https://developers.openai.com/api/docs/guides/tools-video-understanding)使用 Responses。客户端管理的视频需要由客户端回答元数据和片段读取请求，网关不托管视频。
- [公开模型](https://developers.openai.com/api/docs/models/gpt-6.3-astra)的上下文窗口为 1,050,000 token，输入上限 922,000，输出上限 128,000。Codex 以账号目录为准。内置 [Standard 和 Fast 价格](https://developers.openai.com/api/docs/pricing)覆盖 30 分钟缓存写入，以及输入超过 272,000 token 的整次请求计价。

### 选择模型目录使用的客户端版本

在 Codex 渠道的请求头覆盖中，添加一条无条件的 `set` 操作，把 `Version` 设为 `0.160.0` 之类的版本号，即可固定目录查询所用的版本。没有合法的 `Version` 覆盖时，AxonHub 依次尝试从可识别的 Codex `User-Agent` 覆盖提取版本，再使用自动版本。客户端访问 `/codex/models` 时，如果显式传入合法的 `client_version`，本次请求优先使用该值。

AxonHub 启动时会访问 `registry.npmjs.org`，查询 `@openai/codex` 的 `latest` 元数据，即使尚未配置 Codex 渠道也是如此。对可以查询目录的渠道，点击**获取模型**或手动发起模型同步时会再次检查。npm 请求仅读取包元数据，不携带渠道凭据。npm 不可用时，AxonHub 仍可用缓存中的稳定版本或内置版本查询上游账号目录。

### 配置 Codex 认证与路由
1. 使用 Codex 0.172.0 时，在 `${HOME}/.codex/auth.json` 中按下例填写 AxonHub API Key。迁移时删除原有的 `auth_mode` 字段，否则显式的 `apikey` 模式会优先于 PAT 字段。
   ```json
   {
     "personal_access_token": "ah-***"
   }
   ```
2. 编辑 `${HOME}/.codex/config.toml`，让 provider 和认证 API 都指向同一个 `/codex` 兼容入口：
   ```toml
   model = "gpt-6.3-astra"
   model_provider = "openai"
   openai_base_url = "https://your-axonhub-host/codex"
   chatgpt_base_url = "https://your-axonhub-host/codex"
   web_search = "live"

   [features]
   standalone_web_search = true

   # 迁移原先以 OpenAI 为提供商的旧线程时使用。
   [model_providers.OpenAI]
   name = "OpenAI"
   base_url = "https://your-axonhub-host/codex"
   wire_api = "responses"
   requires_openai_auth = true
   supports_websockets = true
   supports_standalone_web_search = true
   ```
   Codex 续写时会按线程里保存的提供商 ID 查配置。保留原来的拼写和大小写，例如 `OpenAI` 或 `axonhub-responses`，在原表内修改地址与认证方式。切换该表到 PAT 时移除其单独指定的 API Key 或命令认证项。顶层的小写 `openai` 是新线程的默认提供商。
3. 在 macOS/Linux 启动 Codex 的同一个 shell 中设置必需的认证 API 地址：
   ```bash
   export CODEX_AUTHAPI_BASE_URL=https://your-axonhub-host/codex
   ```
   Windows 用户请在**系统环境变量**中添加 `CODEX_AUTHAPI_BASE_URL=https://your-axonhub-host/codex`。不要设置独立的目录 URL；whoami、models 和 Responses 请求都使用 `/codex` 入口。
4. 重启 Codex 以加载配置。

恢复旧线程时，为这次启动指定它保存的提供商 ID。假设原 ID 是 `OpenAI`，把下例的 `THREAD_ID` 换成原线程 ID：

```bash
codex resume -c 'model_provider="OpenAI"' THREAD_ID
```

直接运行 `codex` 创建的新线程会使用顶层默认值 `openai`。两个提供商都通过同一个 `/codex` 地址访问网关。

试迁移时可使用独立的 `CODEX_HOME`，在 CLI 或编辑器读取凭据之前，先给它的启动进程设置 `CODEX_AUTHAPI_BASE_URL`。0.172.0 会把传给 `login --with-access-token` 的 `ah-` 密钥识别为 Agent Identity JWT，此网关应使用上面的 PAT 文件配置。交互式 Codex 在账户查询成功后还会校验工作区地址，要求 HTTPS，包括局域网和回环地址。

可在 AxonHub 的 `config.yml` 中启用原生 HTTPS。证书的 SAN 应包含客户端实际访问的域名或 IP；局域网用 IP 连接时签发包含该 IP SAN 的服务端证书。私钥留在网关，Mac 只需信任签发它的根 CA，或给 Codex 设置 `CODEX_CA_CERTIFICATE` 指向该 CA 的 PEM 文件。

```yaml
server:
  port: 8090
  https:
    enabled: true
    port: 8443
    cert_file: "C:/AxonHub/tls/server.pem"
    key_file: "C:/AxonHub/tls/server-key.pem"
```

重启后两个端口共用路由、鉴权和渠道策略。若网关的局域网 IP 为 `10.8.0.30`，客户端的三个地址均填写 `https://10.8.0.30:8443/codex`，并允许客户端访问 TCP 8443。更换证书后重启服务以加载新证书。

本指南使用的兼容入口如下：

- `GET /codex/v1/user-auth-credential/whoami`：本地 API Key 身份信息。
- `GET /codex/api/codex/accounts/check`：Codex 账户选择所需的账户元数据。
- `GET /codex/models`：选定渠道的原生目录与调用者可见模型 ID 的交集。
- `POST /codex/images/generations`：通过普通模型/渠道路由调用原生图片生成接口。
- `POST /codex/images/edits`：通过普通模型/渠道路由调用原生图片编辑接口。
- `POST /codex/alpha/search`：通过选定的搜索渠道执行独立联网搜索。
- `POST /codex/responses`：Responses HTTP/SSE 推理。
- `POST /codex/responses/compact`：供需要独立压缩请求的客户端使用。
- `GET /codex/responses`：Responses WebSocket 推理。

#### 按对话聚合 Trace（重要）
开启内置 Codex 追踪提取后，AxonHub 会将 `Session_id` header 作为 trace ID 使用：

```yaml
server:
  trace:
    codex_trace_enabled: true
```

若 Codex 还会携带其他稳定的对话标识 header（例如 `Conversation_id`），可在 `config.yml` 中将其加入 `extra_trace_headers`，用于在主 trace header 缺失时进行聚合：

```yaml
server: 
  trace:
    extra_trace_headers:
      - Conversation_id
```

**提示**：开启此功能后，AxonHub 会将同一个 Trace 的请求优先转发到同一个上游渠道，从而大幅提高提供商端的缓存命中率（例如 Anthropic 的 Prompt Caching）。

#### 验证
- 启动 Codex 并发送测试 Prompt，AxonHub 日志中应出现 `/codex/responses`。
- 确认模型列表从 `/codex/models` 加载，且选定渠道仍可用于推理。
- 在「API 密钥 → 查看 → Codex（原生兼容）」中点击「验证模型访问」，可以查看该密钥实际可选的模型和目录声明的加速档位。系统设置中的目录测试显示上游返回的模型数。
- 使用私有 CA 时，给启动进程设置 `CODEX_CA_CERTIFICATE`，指向 CA 的 PEM 文件。HTTPS 服务端需要提供由该 CA 签发的站点证书。`CaUsedAsEndEntity` 表示服务端误将 CA 证书当作站点证书。
- 如果 Codex 客户端使用账户发现功能，请确认使用同一 API Key 可以访问 `/codex/api/codex/accounts/check`。
- 图片生成和编辑分别使用 `/codex/images/generations` 与 `/codex/images/edits`；实际路由到的推理渠道不一定是目录渠道，但必须提供对应的原生图片端点和模型。
- 启用 AxonHub 的追踪功能可查看提示词、回复及延迟信息。

Codex 0.172.0 的原生 V2 压缩通过 `/codex/responses` 发送 `compaction_trigger`，需要独立压缩的客户端可使用 `/codex/responses/compact`。历史笔记需要单独的服务。Fast 和 Ultrafast 的显示取决于模型目录，实际执行取决于可用推理渠道。使用 GIF 生图时可启用 `features.image_generation_animation`，并选择支持所需输出的渠道。

自定义网关的 HTTPS 基址以 `/codex` 结尾时，客户端可自动发现当前 API 密钥可见的模型。网关分别转发响应字段与流事件字段排除请求头，并保留缓存搜索和索引搜索设置。

兼容性 CI 使用官方 Codex CLI 0.180.0，以 `gpt-6.3-astra` 运行，覆盖 PAT 认证、独立搜索、会话续接，以及 `codex exec --json` 的 `final_answer` 消息阶段。Codex Desktop 附带的浏览器标签页上下文，在转到 HTTP 或 Chat 上游时会保留 `external_browser_tabs` 来源标记。

新建本地任务时，可用 `codex exec --effort low --verbosity high --reasoning-summary detailed --service-tier fast "概括项目"` 指定推理强度、回答详略、推理摘要和 Fast 档位。`exec resume` 需省略 `--service-tier`。具体可用选项取决于模型。网关会把 Codex 模型目录中的 `image/png` 等 MIME 类型归并为 `image` 等输入类型，仅对 Codex 官方后端移除公开 API 的显式缓存断点。

若 Codex 中转渠道配置了 WebSocket，HTTP(S) 端点在握手时返回 426，网关可向同一端点回退一次 HTTP。带 `previous_response_id` 的续接请求、已写入 WebSocket 的请求及握手后发生的错误都不会触发此回退。如果中转服务只支持 HTTP，可直接选择 HTTP 传输，省去握手。

Codex CLI 0.179.0 会在同一回合内复用 HTTP 连接，无需在网关额外配置。AxonHub 会透传 Responses 请求中的 `client_metadata.originator`。模型目录中的 `defer_skill_tools`、`short_skill_tool_descriptions` 和 `defer_environment_context` 可选字段沿用上游模型配置。

Codex 内置目录默认使用 GPT-6.3 Astra。AxonHub 按当前密钥可见的模型转发上游目录。Ultra、Persistent 和时钟工具是否可用由提供商决定。Chat 上游未指定消息阶段时，网关会将工具调用前的文字标为 `commentary`，将以 `stop` 结束的文字标为 `final_answer`。

Codex CLI 0.179.0 续接会话时沿用已保存的模型、提供商和推理强度，除非显式覆盖。使用 `codex exec resume` 时，管道输入会追加到命令行提示。自定义提供商可用可信的 `usage_url` 查询本月美元消费。AxonHub 的 `GET /v1/usage` 返回当前密钥的累计用量，请勿将其填入该配置项。

Codex 0.179.0 可从上游模型目录读取可选的 `model_messages.persistent_turn_budget` 回合时间预算。Responses 流会转发上游的 `safety_buffering_released` 元数据事件，CLI 收到后即可收起缓冲提示。

自 Codex 0.175.0 起，自定义提供商表应写入 `config.toml`。CLI 已弃用 `-c`，上例的旧配置项 `model_provider` 仍可使用。要在 Codex 诊断信息中查看网关请求 ID，可将 AxonHub 的 `server.trace.request_header` 设为 `X-Request-Id`，让 CLI 通过首选响应头读取该 ID。

### 使用模型配置文件
AxonHub 的模型配置文件支持将请求模型映射到具体提供商模型：
- 在 AxonHub 控制台创建配置文件并添加映射规则（精确名称或正则）。
- 将配置文件绑定到 API Key。
- 切换活动配置文件即可更改 Codex 的行为，无需调整本地工具设置。

<table>
  <tr align="center">
    <td align="center">
      <a href="../../screenshots/axonhub-profiles.png">
        <img src="../../screenshots/axonhub-profiles.png" alt="Model Profiles" width="250"/>
      </a>
      <br/>
      Model Profiles
    </td>
  </tr>
</table>

#### 示例
- 请求 `gpt-4` → 映射到 `deepseek-reasoner` 以获取更准确的回复。
- 请求 `gpt-3.5-turbo` → 映射到 `deepseek-chat` 以降低成本。

### Responses Lite 续接兼容

上游明确拒绝加密思考后，有界重试会原位保留 Responses Lite 的 `additional_tools` 定义和 GPT-6 的 `configuration_update`。恢复仍要求可见历史完整、工具调用与结果匹配；不会丢弃不透明压缩项、未解析引用或加密函数参数。本地压缩桥接与后续加密思考恢复是两个独立阶段。

上游明确拒绝 `internal_chat_message_metadata_passthrough` 时，可为 Codex 所有携带该元数据的输入项建立兼容规则，包括 `custom_tool_call_output` 上的 `cell_id` 元数据。仅移除该可选元数据属性，保留 ID、工具输出、参数、密文及其他请求字段；继续按渠道、端点、模型、凭据隔离，并遵守六小时持久化有效期。

Codex 的 5 小时、7 天及上游已报告的 GPT-Reserve 窗口显示浏览器本地时区的绝对重置时间（`yyyy-MM-dd HH:mm`）。上游未返回的时间不推测补造；主窗口悬停详情仍保留相对倒计时。

各窗口保留上游报告的实际使用比例。账户整体耗尽不会把尚有余量的周窗口改成已用 100%；普通额度耗尽时，渠道仍按配置的配额路由策略处理。

### 本地压缩检查点

`auto` 会保留原生历史直到实际收到拒绝。条件满足时，网关先完整重放保留的文本历史，或在目标渠道生成并保留原生 V2 压缩项，再考虑文字总结。详见[续聊恢复与质量边界](responses-performance.md#跨渠道保持原生压缩状态)。

上游返回 `validation_error` / `invalid encrypted summary`，或具体 reasoning 项的 `reasoning hydration failed: Encrypted content could not be decrypted or parsed.` 时，会进入已有的有界恢复流程。只有完整匹配的加密拒绝、完整可见历史和匹配的项目/API Key 才允许恢复。先保留原生检查点修复被拒绝的思考；检查点仍被拒绝时，再使用已认证的保留源历史或已保存摘要。历史不足或重试预算耗尽时停止，不补造历史。

本地加密的子代理消息与工具参数会先完成认证恢复，再检查压缩历史是否完整；首次恢复和后续命中已确认恢复缓存的请求都采用这一顺序。恢复后的工具参数、调用与结果关联、子代理消息前缀保持不变；未知密文、内容被篡改或项目/API Key 不匹配时，仍在发送上游请求前停止恢复。 关闭请求体透传时，转换层也会保留加密参数标记。只解开受支持的本地 `message` 封装，不会因恢复该字段而丢弃声明了其它加密参数的标记。

新的本地桥接结果通过 `axonhub-local-v2` 引用携带经过认证加密的摘要。服务重启或请求日志清理后，可以直接恢复，不需要重新生成摘要。引用绑定压缩项 ID、API key、项目和安装实例密钥。恢复数据库备份时应一并保留安装实例密钥；更换该密钥会使此前的加密引用失效。

对于旧的 `axonhub-local-v1` 引用，AxonHub 先使用已有检查点或原压缩记录。原记录过期后，仅在线程、压缩窗口、完整的已有输入前缀及工具身份均匹配时，才从已完成的后续请求恢复。客户端内部执行元数据，以及 reasoning content 缺省与 null 的区别，不阻断该比较。恢复的原始摘要会加密保存，并与普通请求日志分开保留。历史缺失或分支不匹配时明确报错，不推测生成替代摘要。

### 前台失败后的后台记忆费用控制

当标记为 `request_kind=turn` 的前台请求最终失败时，网关取消同一项目、API Key 和线程内正在运行的 `request_kind=memory` 请求，并暂停新的后台记忆请求 5 分钟。新请求在访问上游前返回 HTTP 400 和 `codex_memory_paused`；暂停期间仍可正常重试前台对话，新发起的前台请求成功后提前解除暂停。中间一次已恢复的渠道错误不会触发暂停，后台记忆自身失败不会延长暂停。

前台完成按请求开始顺序判定；较旧的并发失败晚到时，不会覆盖较新的成功。五分钟到期在下一次请求进入时检查并放行；解除暂停只更新内存状态，不产生新的 LLM 请求，也不会自动重发已取消的记忆任务。新的记忆任务仍由 Codex 客户端调度。网关运行日志中的 `Codex background memory admission resumed` 会标明 `foreground_succeeded` 或 `pause_expired`，请求列表中此前失败的记录保持不变。

每次 WebSocket 帧内的任务元数据优先于连接建立时的 prewarm 元数据。其他线程、其他 API Key、子代理、搜索和压缩请求不因此被取消。该策略需要客户端提供明确的任务类型与线程身份；它不会永久关闭记忆功能，也不能退回上游已经处理的 token。暂停状态保存在当前网关进程的有限内存缓存中，重启后清除。

### Codex 0.154.0 兼容

网关原位保留 `configuration_update`，不为其补造消息 ID，并保留客户端传入的 `client_metadata.parent_response_id` 和 `guardian_credits_requested`。没有 Codex 身份信息的请求默认使用 0.154.0；客户端明确传入的身份信息仍优先。

附加配额数据保留上游报告的 `normal_model_slug` 元数据，不据此重映射请求模型。被动配额查询不声明 `x-openai-codex-luna-reserve: 1`；该能力头适用于能执行 Reserve 选择的客户端，见 [Codex 0.154.0 配额客户端](https://github.com/openai/codex/blob/rust-v0.154.0/codex-rs/backend-client/src/client/rate_limit_resets.rs)。

### Codex 0.162.x 兼容

网关在 Responses 转换和流聚合中保留 `partial_answer` 阶段及显式的 `end_turn: false`。一次推理完成不等于 Codex 当前轮次结束。放在 developer 输入消息中的基础指令、增量 `additional_tools` 声明和工具移除通知保持原有历史顺序。

网关生成的流终止错误使用 `response.failed`，合法重试时间位于 `response.error.headers`，也保留 WebSocket 嵌套错误中的重试提示。原有重试预算和硬额度处理继续生效。正常 Responses 错误转换保留提供商的 misalignment 详情及不透明 `review_target`；隐藏/自定义错误策略继续省略这些详情。

Codex 0.162.0 新增自定义提供商能力覆盖。如果所选 AxonHub 渠道支持原生压缩或已启用本地压缩桥接，可选用以下客户端配置启用 V2 `compaction_trigger` 协议：

```toml
[model_providers.axonhub-responses.capabilities]
remote_compaction = "v2"
external_web_access = true
```

`remote_compaction = "unsupported"` 表示在客户端执行压缩。`external_web_access` 控制 Codex 是否可以请求实时网页搜索，不授予上游搜索能力或账户权限；省略字段时保留客户端的提供商默认值。详见[官方能力定义](https://github.com/openai/codex/blob/rust-v0.162.0/codex-rs/model-provider-info/src/capabilities.rs)。

缺省 Codex 身份版本为 0.164.0，显式客户端身份和动态稳定版刷新继续优先。托管检查使用 0.162.1 / 0.163.0 × gpt-6-sol / gpt-6.1-sol 回环矩阵；两个版本均检查部分回答续传、developer 输入指令、网关失败帧的重试等待、加密 agent-message 传递、用量、并发和取消，不代表真实提供商账户可用性验证。

[0.163.0 版本](https://github.com/openai/codex/releases/tag/rust-v0.163.0)默认启用 instant steering，并在复用 WebSocket 前等待取消确认。网关会确认属于当前连接且已经结束的响应的迟到 interrupt，并排空在终止响应之后到达的确认；中继不返回确认或确认 ID 不匹配时淘汰该连接，保留终止响应和用量。网关同时保留可选的 `output.encrypted_content` 回放、`history_initialization` 元数据及上游模型目录字段。后台压缩和工具输出保留仍由客户端控制，不凭空开启模型或 Daybreak 权限。

#### Instant steering

Codex 0.162.0 默认启用已有的 `instant_interrupt` 客户端功能。在 Responses Lite WebSocket 模式下，客户端发送 `response.interrupt` 和 `mode: "discard_partial_items"`，读取被中断响应的终态后再携带新输入继续。AxonHub 已在当前连接转发该控制事件，保留已完成输出与用量，并从中断快照中排除未完成项目。HTTP 模式走已有取消路径；所选上游不支持主动中断时，网关不能替它实现同等能力。

公开的[轮内 steering API](https://developers.openai.com/api/docs/guides/steering) 仍只允许 `response.steer` 携带 `type`、`previous_response_id`、`input`，不应额外添加 `instant` 字段。公开 API 的排队 steering 与 Codex 客户端中断流程分别遵循各自的终态和工具结果处理规则。

### 常见问题
- **Codex 认证失败**：确认 `${HOME}/.codex/auth.json` 的 `personal_access_token` 是有效的 AxonHub API Key，并确认 `CODEX_AUTHAPI_BASE_URL`、`openai_base_url` 和 `chatgpt_base_url` 指向同一个 `/codex` 入口。
- **模型列表为空或不可用**：确认兼容开关已开启、已选择 Codex 渠道，且该渠道的 `/models` 接口通过设置页测试。目录过滤不代替推理授权。
- **模型结果异常**：检查 AxonHub 控制台中当前启用的配置文件映射，必要时禁用或调整规则。

### 相关文档
- [追踪指南](tracing.md)
- [OpenAI API 文档](../api-reference/openai-api.md)
- README 中的 [使用指南](../../../README.md#使用指南--usage-guide)


## Codex 0.159.2 与 GPT-6.1 Sol

网关识别 `gpt-6.1-sol` 和本地别名 `gpt-6.1-sol-fast`。仅在请求未指定服务档位时，Fast 别名设置 `service_tier: priority`。明确传入的客户端版本仍优先，缺省版本更新为 0.159.2。

[公开 API 模型](https://developers.openai.com/api/docs/models/gpt-6.1-sol)支持 `low`、`medium`、`high`、`xhigh`、`max`，API 默认值为 `medium`。Codex 0.159.2 使用自身预设（默认 `low`，另有客户端 `ultra` 选项）；网关不会用 API 默认值覆盖客户端的明确选择。迁移请求中不支持的 `none/minimal` 映射为 `low`，包括保持原顺序的 `configuration_update` 项；启用推理时移除不支持的采样和 logprob 参数。工具调用应使用 Responses 出口，该模型的 Chat Completions 出口仅支持无工具请求。

内置目录记录官方标准输入/缓存读取/缓存写入/输出价格，分别为每百万 token $2/$0.10/$2.50/$10，并包含 >272K 上下文价格和 Fast 模式元数据。实际计费仍以既有渠道价格配置为准。[Astra Ultrafast](https://developers.openai.com/api/docs/guides/ultrafast-mode) 使用 `service_tier: ultrafast`；目录已补充元数据，HTTP、WebSocket、转换和响应使用量路径保留该档位。当前官方 API 指南也已支持 GPT-6.1 Sol Ultrafast；原生客户端按钮仍以账号目录提供的能力为准。

首个有效输出前发生 TLS `bad record MAC` 时，按上游传输失败分类并复用既有有界重试。如果已根据明确拒绝修复加密 reasoning，后续重试保留该修复和可见历史。TLS 验证不变。缺少加密错误码或精确 item 拒绝的通用 HTTP400 不会触发删除历史。上游连接或容量仍不可用时，重试仍可能失败。

DevDay 的 Agents API 浏览器会话使用独立 `/v1/agents/sessions` 生命周期；Private Safety Processing 属于组织/项目开通配置，不会随 Responses 模型更新而启用。Decisions API 公告仍为有限预览，本次未找到稳定公开的请求契约。本次更新不宣称已支持这些独立服务。

在上游 WebSocket 活跃期间，GPT-6 系列（包括 Sol 6.1 和本地 Fast 别名）可发送 `response.steer`。控制帧仍绑定同连接已注册的响应，并使用既有有界队列；GPT-5.6 及更早模型不开放该功能。参见[中途调整指令](https://developers.openai.com/api/docs/guides/steering)。

## GPT-6.2 Astra 与 Sol

将 `gpt-6.2-astra` 或 `gpt-6.2-sol` 添加到上游确实提供该模型的 Responses 或 Codex 渠道。Chat Completions 仍可处理无工具请求；有工具时，AxonHub 优先选择实际模型已配置的 Responses HTTP 或 WebSocket 出口，只配置 Chat 的出口会在本地拒绝工具请求。既有模型映射、API Key、账号授权和渠道范围不变。`-fast` 和 `-ultrafast` 是 Codex 档位的网关别名，不是公开 API 模型 ID；显式指定的档位优先。

两款模型的 `none` / `minimal` 均迁移为 `low`，并移除不支持的采样及 logprob 参数。公开 OpenAI 出口将旧 `prompt_cache_retention` 迁移为 `prompt_cache_options.ttl: "30m"`，已有显式 TTL 时不覆盖。`"12h"` 只用于公开 Responses。这些公开缓存字段不会发给 Codex 私有出口。参见 [OpenAI 迁移指南](https://developers.openai.com/api/docs/guides/latest-model#migration-quickstart)。

为保留推理，追加 `configuration_update`、`additional_tools` 和新消息，不重写历史前缀；续传时按原顺序携带原始条目及加密推理。网关不会恢复上游因前缀、模型、终端用户或组织变化而丢弃的推理。兼容的原生渠道可启用请求体透传，减少对有效请求的重新编码。参见[保持前缀不变](https://developers.openai.com/api/docs/guides/keep-prefix-unchanged)。

目录记录 Standard 和 Fast 价格，包括超过 272,000 输入 token 的档位和 30 分钟缓存写入价。不修改现有计费配置；12 小时写入价和限时 Ultrafast 价格见[官方价表](https://developers.openai.com/api/docs/pricing)。本次不新增后台完成窗口折扣的处理。

6.2 发布时曾用官方 Codex 0.169.0 和两个模型 ID 做过回环验证。

## 搜索专用渠道

在 Codex 渠道的编辑窗口开启 **仅搜索** 后，该渠道只接收 `openai/search`（`/v1/alpha/search`）请求，不再参与 Responses HTTP、Responses WebSocket、Chat Completions、压缩或其他生成路由。关闭后恢复原有路由方式。

搜索专用渠道可在“搜索模型”中明确选择 GPT-5.6 及以上模型。例如，来自 `gpt-6-astra` 的搜索可固定使用 `gpt-6.1-sol`。选择“跟随请求模型”或未指定时，沿用当前对话在搜索请求中携带的模型；不会选取默认测试模型或其他任意模型。项目与 API Key 的渠道范围、标签及配额限制继续生效。

该设置不会让不支持搜索的上游获得搜索能力。搜索专用渠道的 `/alpha/search` 不可用时会返回错误或按既有重试策略尝试其他渠道，禁止在该渠道回退到 `/responses` 模拟搜索。

联网搜索策略提供“原生搜索”“使用其他渠道”和“仅 MCP”。对不支持独立搜索的生成渠道，选择“使用其他渠道”会在候选筛选时排除它，`openai/search` 直接选择其他符合项目/API Key 范围、标签与配额约束的渠道；没有可用渠道时立即返回无可用路由，不在已排除渠道上消耗重试次数。该设置保留正常对话及其搜索工具声明，不控制上游自行执行的 hosted search。“仅 MCP”还会移除生成请求中的原生搜索工具。前端不会同时启用“仅搜索”和“使用其他渠道”；外部写入的冲突配置以不接收独立搜索为准。

旧的“兼容搜索”配置升级后按原生搜索读取；已移除 GPT-5.5 Responses 模拟搜索、能力缓存和 Responses Lite 搜索工具注入及重试。原生搜索接口不可用时按现有跨渠道重试策略处理，不改发生成请求。

### Codex CLI 0.164.0

Codex 可在处理排队的 agent 消息之前，读完被中断的 WebSocket 响应。
已交付的 `response.incomplete` 若原因是 `interrupted`，会保留响应 ID 供下一次
增量续接。AxonHub 将其记录为已取消，保留终态确认的输出，不把中断当成任务成功。
Token 上限及其他未完成原因仍按失败处理。

可选的 `prompt_cache_key` 与 `Session-Id` 相互独立：显式自定义键原样保留，
省略时不补造缓存键。客户端 metadata 补丁由 Codex 合并后发送，AxonHub 转发其结果。
CI 兼容矩阵包含真实 0.164.0 CLI，使用本地模拟上游，不调用付费模型。

### GPT-6.1 Terra 与资源不匹配恢复

`gpt-6.1-terra` 支持 `none`、`low`、`medium`（默认）、`high`、`xhigh` 和 `max`。工具调用应使用 Responses 渠道；Chat Completions 可处理文本请求，但不支持该模型的工具调用。网关保留 `none`，将旧 `minimal` 映射为 `low`，处理 `configuration_update` 时保留原始推理前缀。`gpt-6.1-terra-fast` 别名使用同一模型与 priority 服务档位。

内置模型目录的 Standard 单价为每百万 token：输入 $1、缓存读取 $0.05、30 分钟缓存写入 $1.25、输出 $5。输入超过 272,000 token 时，整次请求的输入及缓存单价翻倍、输出单价乘以 1.5；Fast 为 Standard 的两倍。12 小时缓存写入基础价为 $2.50，另计长上下文及档位倍率；使用该保留时间时应配置对应渠道价格。详见[官方模型文档](https://developers.openai.com/api/docs/models/gpt-6.1-terra)。

第三方 Codex 渠道明确返回 Azure 资源不匹配后，网关自动恢复该次请求。原渠道开关已删除，旧保存值也不再生效。首次请求保留原生历史；被拒绝的请求可使用可读的保留历史兼容重试一次。原生压缩检查点可能需要额外的历史摘要请求。这次修正不会形成对后续请求持续删除条目 ID 与加密推理的策略，也不改变 `prompt_cache_key` 或放宽重试预算。缺少保留历史时明确报错，不静默丢弃上下文。

### 独立搜索与生图渠道

“联网搜索工具”和“图像生成工具”用于将渠道专门提供给其他对话的独立工具调用。开启任意一个后，普通 Responses、Chat 和续接请求不再选择该渠道；两个都开启时承接搜索和生图。关闭开关不代表渠道不支持工具：下方的“联网搜索策略”和“图像生成策略”分别决定使用本渠道原生接口，还是让其他可用渠道处理。

工具开关旁可以选择搜索模型或生图模型。生图模型可从已支持及本次已获取的模型中选择，保存时自动保留所选模型；“跟随请求模型”保留调用者型号。模型选择是明确的渠道级路由配置，独立工具仍受项目/API Key 的渠道范围约束。

官方 Codex 的对话目录不枚举独立图片模型。获取时会补充当前官方图片系列：`gpt-image-2`、`gpt-image-2.5-sunburst`、`gpt-image-2.5-flare`、`gpt-image-2.6-sunburst`、`gpt-image-2.6-flare`。这是目录补充，不是账号权限探测；第三方渠道保留其实际返回的列表。Codex 0.166 的独立生图扩展固定发送 `gpt-image-2`，可以通过生图模型选择明确指定实际处理型号。`complexity` 与 `quality` 分别转发。

### 兼容登录下的速度档位

使用与其他策略一致的“速度档位”下拉选择“跟随请求”“标准”“Fast”或“Ultrafast”。默认跟随请求；客户端明确指定的服务档位或加速模型名优先于渠道默认值。

中转站已配置对应的 `-fast` 或 `-ultrafast` 型号时，自动使用所选档位的准确型号；两个型号同时存在时分别匹配，不再用一个布尔开关混合处理。没有对应别名或使用官方 Codex 时，发送基础模型和 `service_tier`：标准为 `default`，Fast 为 `priority`，Ultrafast 为 `ultrafast`。实际速度和可用性由上游决定。

已启用的已知加速别名也可出现在 Codex 模型选择器中，继承目录源基础型号的原生指令和工具元数据；不会替换上游已提供的同名目录条目，也不会增加调用者不可见的模型。
