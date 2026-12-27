# MCP 授权后仍然只能查询

在网站的「设置 → MCP 接入 → 已授权连接」查看当前有效连接的服务端工具清单。客户端可能有多个连接，先在实际使用的连接上调用 `get_library_info`。

| 返回值 | 处理方式 |
| --- | --- |
| `scope` 仅有 `creative-library:read` | 确认选择了正确的连接。需要给只读连接增加编辑权限时，重新授权并选择「允许读取和编辑」。 |
| `scope` 含 `creative-library:write`，且 `fields.scope` 列出 `update_record`、`upload_image` | 服务端已经提供编辑和追加图片功能。若客户端仅显示查询工具，请刷新该应用的工具清单，等待同步后再试。无需重复授权。 |
| 连接已过期或已撤销 | 重新连接并授权。失效连接不再显示可用工具。 |

## 接口核对

- `GET /api/mcp/connections` 返回当前账号的连接。有效连接在 `items[].tools` 列出工具名。撤销、过期的连接省略此字段。
- MCP 的 `tools/list` 按实际授权返回工具。只读授权提供 `get_library_info`、`search`、`list_records`、`fetch`，编辑授权再提供 `update_record` 和 `upload_image`。两种授权均无删除工具。
- `get_library_info` 的 `scope` 保留原有机器可读的授权范围，`fields.scope` 是便于对照的工具名称说明。工具清单响应沿用 SDK 的 `Cache-Control: no-cache, no-transform` 并声明 `Vary: Authorization`，让 HTTP 缓存按授权信息区分响应并重新验证。客户端管理的本地工具清单仍需由客户端同步。
- 上传成品图时，先用 `fetch` 核实商品及具体口味，再以完整的标准 Base64 发送图片。上传后核对附件名与字节数。遇到网络中断先回读，再按需重试同一图片，避免重复操作。
