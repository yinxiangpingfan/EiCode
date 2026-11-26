---
id: eicode-codemode
parent: eicode-arch
type: module-design
title: codemode 脚本运行时
status: draft
depends-on: [eicode-tool, eicode-prompts]
---

# codemode 脚本运行时(internal/codemode)

让模型用一段 JavaScript 调用 MCP 工具:`codemode` 工具的输入是脚本体(作为 async 函数体执行),脚本里 `await tools.mcp__<server>__<tool>({ ...args })`;每次工具调用在宿主与脚本之间往返、不经过模型,只有脚本的输出回到模型。为什么走这条路而不走 ToolSearch 延迟加载,见架构决策记录。

## 边界

- 拥有:goja 运行时的装配(每次调用新建运行时与事件循环,跑完即弃)、`tools` 桥、查找函数、输出收集与结果格式、选项行、超时/中断与调用次数限制、`codemode` 工具的 `tool.Tool` 定义。
- 依赖:goja + goja_nodejs/eventloop、`tool`(Tool/NestedCaller/CheckArgs/RenderSignature)、`prompts`(全部模型面文案)。工具目录经 `Catalog` 接口注入(cmd 用 `eicode-mcp` 适配),嵌套调用经 ctx 里的 `tool.NestedCaller`(由 `eicode-agent` 实现)。不 import agent/mcp/perm。
- 不做:内置工具的脚本调用(脚本里只有 MCP 工具)、图片输出、跨脚本状态(`store/load`)、堆内存上限(已知限制:靠超时、调用上限、输出截断兜底)。

## 脚本环境

- `tools` 是 Proxy:键为完整工具名与标识符变体(`-`→`_`);访问不存在的名字抛 `TypeError` 并附本地搜到的相近名字。`tools.<name>(args)` 返回 Promise:参数必须是对象 → `tool.CheckArgs` 按目录里的 schema 预检(错误附完整签名,模型一次即可自纠)→ 调用预算 → 在别的 goroutine 调 `NestedCaller` → 结果经事件循环 resolve 为对象 `{ text, images }`(`images` 每项 `{ mimeType, data(base64), path }`,类型恒定,多数工具为空数组)/ reject 带原文的错误(权限拒绝、工具自报错误、传输失败)。
- 查找函数:`ALL_TOOLS`(`{name, description}`)、`searchTools(query, {limit?, namespace?})`(名称命中优先于描述命中、多词全中、默认 8 条、可按 server 过滤)、`describeTool(name)`(描述 + `tool.RenderSignature` 的 TypeScript 签名)、`describeNamespace(name)`(接受 coffee、mcp__coffee、mcp-coffee;返回 server 的说明、instructions 与工具名)。查不到返回 `undefined`。
- 输出:`text(v)`(字符串原样,其余 JSON)、`console.log/info/warn/error/debug`、顶层 `return`、`exit()`(立即按成功结束并忽略其后的输出与调用)。`image(img)` 把一张图交给模型(接受 `images` 数组的元素,也接受 MCP 原始图片块):校验类型与 base64、每段脚本 ≤20 张且 ≤16 MB、没有临时副本就写一份;图片只在脚本显式 `image()` 时才回模型,只 `return` 带图的对象不会输出图片。图片随 `Result.Images` 交给工具层,文本里每张一行 `[image N: <类型>, <大小>, saved to <路径>]`,排在文本项之后、console 块之前。
- 选项行:首行 `// @options: {"timeout_ms": N}`,缺省 120s、上限 600s;不是合法 JSON、未知字段、超出上限都在运行前报错;选项行替换为空行,堆栈行号与用户代码一致。
- 限制:每段脚本最多 64 次调用;脚本结束时仍在进行的调用被取消;等待永不 settle 的 Promise 不做即时检测,靠超时结束。
- 失败语义:单个调用失败只 reject 它自己的 Promise(脚本可捕获后继续);脚本抛错才使整段失败,已执行的调用不回滚。

## 结果格式(对齐 pi)

成功:`Script completed\nWall time N seconds\nOutput:\n` + 文本项(多于一个时各带 `==> text N/M <==`)+ `<console_output>` 块;失败:`Script failed …` 保留部分输出,再接 `Script error: <名字>: <消息>` 与堆栈。ctx 取消(用户中断)标为中断并连带取消嵌套调用;最终文本经 Registry 的统一截断。

## 工具

`NewTool(cat)` 产出 `tool.Tool{Name: "codemode", CanParallel: false, Plan: true}`;Validate 要求对象里有非空 `code` 并校验选项行;Execute 从 ctx 取 `NestedCaller`(缺失时脚本内的调用被拒绝为「不可用」)。只有在配置了走 codemode 的 server 时才由 cmd 注册——没配 MCP 的用户工具表字节级不变。工具描述由 `eicode-prompts` 维护,不含任何工具名单。
