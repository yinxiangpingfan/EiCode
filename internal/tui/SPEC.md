---
id: eicode-tui
parent: eicode-arch
type: module-design
title: 聊天 TUI
status: draft
---

# 聊天 TUI(internal/tui)

go-tui(GSX)实现的全屏聊天界面,中文文案。

## 边界

- 拥有:布局、消息渲染、输入处理、流式状态、思考折叠交互、命令(`/new` `/exit`)、状态栏。
- 依赖:llm 仅类型(`Provider`、`Event`、`Message`);store 的会话 API。**不 import 任何具体适配器**(架构铁律)。
- 不做:协议、HTTP、存储格式。

## 布局与交互

- flex-col:标题栏(`EiCode · provider/model · 会话状态`)→ 聊天滚动区(grow,ref + scrollOffset,新内容到底自动跟随、用户上翻则停止跟随)→ 底部 textarea + 状态行(累计 tokens、上轮耗时、流式中指示)。
- 输入:textarea 多行,Enter 提交,Shift/Alt+Enter 换行;流式期间输入区锁定并显示可中断提示(Ctrl+C 中断当前流)。
- 流式:事件 channel 经 `tui.Watch` 回调更新 State;正文绑定 `markdown` 组件流式重渲染。
- **思考折叠**:ThinkingDelta 以暗色斜体实时流出;首个 TextDelta 到达即折叠为「✻ 思考了 Ns」(elapsed 从首个思考 delta 起算),展开/收起 keybind 或点击;无正文的纯思考回复不折叠。
- 命令:输入以 `/` 开头按命令处理——`/new` 新会话(旧会话文件保留)、`/exit` 退出;未知命令提示。Ctrl+C:流式中=中断,空闲=退出。

## 不变式

- 会话恢复:启动时 store.Open() 装载最近会话历史并渲染;`/new` 后从空历史开始。
- 每轮完成(或中断)才把该轮写 store;流式中退出不得写半截轮。
- UI 报错显示在状态行(错误摘要一行),详情进开发日志。
