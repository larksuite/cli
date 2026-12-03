---
name: lark-mindnotes
version: 1.0.0
description: "飞书思维笔记：获取节点列表、创建和更新节点，支持图片 token 及可选的 width、height（单位 px）。当用户需要读取或编辑思维笔记节点、设置图片宽高时使用。"
metadata:
  requires:
    bins: ["lark-cli"]
  cliHelp: "lark-cli mindnotes --help"
---

# mindnotes (v1)

**CRITICAL — 开始前 MUST 先用 Read 工具读取 [`../lark-shared/SKILL.md`](../lark-shared/SKILL.md)，其中包含认证、权限处理**

## 图片节点

`nodes.create` 用于创建或更新节点。图片放在 `nodes[].images[]` 中：

```json
{
  "nodes": [
    {
      "node_id": "node_abc123",
      "images": [
        {
          "token": "img_abc123",
          "width": 1200,
          "height": 800
        }
      ]
    }
  ]
}
```

`token` 必填；`width`、`height` 均为可选浮点数，单位为 px，范围为 0–132070。
调用前运行 `lark-cli schema mindnotes.nodes.create` 核对完整参数。

## API Resources

```bash
lark-cli schema mindnotes.<resource>.<method>   # 调用 API 前必须先查看参数结构
lark-cli mindnotes <resource> <method> [flags] # 调用 API
```

> **重要**：使用原生 API 时，必须先运行 `schema` 查看 `--data` / `--params` 参数结构，不要猜测字段格式。

### nodes

  - `create` — 创建/更新思维笔记节点
  - `list` — 获取思维笔记节点列表

## 权限表

| 方法 | 所需 scope |
|------|-----------|
| `nodes.create` | `mindnote:node:create` |
| `nodes.list` | `mindnote:node:read` |

