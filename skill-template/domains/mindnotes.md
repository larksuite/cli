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
