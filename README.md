# emby-virtual-lib

一个用于 Emby 的反向代理，可以自定义并注入虚拟媒体库、修改 API 响应、为媒体库提供自定义图片。项目使用 Go 编写，便于部署和与现有 Emby 服务器集成。

**简体中文** · [English](./README-en.md)

## 功能特性

- 在 Emby 视图中注入虚拟媒体库
- 支持 Docker 部署
- 支持 YAML 文件配置

## 配置说明

在项目根目录下创建 `config.yaml` 文件：

```yaml
emby_server: http://192.168.33.120:8096
log_level: info
emby_api_key: 1234567890
hide:
  - music
  - tvshows
  - movies
  - boxsets
  - playlists
library:
  - name: 所有电影
    collection_type: movies
    source: {type: collection_members, id: "8960"}
    image: ./images/movie.png
  - name: 所有电视剧
    collection_type: tvshows
    source: {type: collection_members, id: "8961"}
    image: ./images/tv.png
  - name: 标签
    collection_type: mixed
    source:
      type: library
      id: "12345"
      filter: {type: tag, id: "10247"}
  - name: 类型
    collection_type: mixed
    source:
      type: library
      id: "12345"
      filter: {type: genre, id: "246"}
  - name: 工作室
    collection_type: mixed
    source:
      type: library
      id: "12345"
      filter: {type: studio, id: "10242"}
  - name: 演员
    collection_type: mixed
    source:
      type: library
      id: "12345"
      filter: {type: person, id: "10232"}
```

- `emby_server`：你的 Emby 服务器地址
- `emby_api_key`：（可选，默认空）如果希望自动生成媒体库封面，则需要设置 Emby API Key
- `log_level`：（可选，默认 info）日志级别，可选值：`debug`、`info`、`warn`、`error`
- `hide`：（可选，默认空）如果希望隐藏某些媒体库，则可以设置该选项
- `library`：要注入的虚拟媒体库列表，每个库需包含：
  - `name`：媒体库显示名称, 须唯一
  - `collection_type`：必填。电影库用 `movies`，剧集库用 `tvshows`，混合内容或直接列出分集的库用 `mixed`。
  - `source.type` 和 `source.id`：必填，填入 Emby 中现有的库或合集 ID。`library` 递归查询原生库。`collection_members` 只读取原生合集的直接成员。
  - `source.filter`：仅 `library` 可以设置。填写筛选的 `type` 和单个 Emby `id`。类型包括 `tag`、`genre`、`studio` 和 `person`。
  - `image`：自定义封面路径，可省略。
  - `home_section`：（可选，主要面向 Emby 4.10+ 首页分区）自定义首页分区样式与位置：
    - `enabled`：是否显示在 4.10 首页推荐分区中，默认 `true`；设为 `false` 表示仅出现在「我的媒体」。
    - `in_views`：是否出现在「我的媒体」瓷砖中，默认 `true`；设为 `false` 表示仅作为 4.10 首页专题行展示（不占用媒体库位置、不生成封面，且在 Emby 4.8/4.9 的 `/Views` 中也会隐藏，因此仅建议在 Emby 4.10+ 上使用）。
    - `title` / `subtitle`：自定义首页分区标题与标题下方的副标题。
    - `view_type`：展示形态，支持 `cards`（默认卡片）、`spotlight`（焦点大图轮播）、`buttons`（按钮）、`list`（列表）。配合 `position: top` 使用 `spotlight` 可渲染为首页顶部大图轮播横幅。
    - `position`：在首页中的位置，支持 `top`（顶部第 1 位）、`before_latest`（默认，原生最新行之前）、`after_latest`（原生最新行之后）、`bottom`（最底部）。
    - `image_type`：卡片图片样式，支持 `Primary`（竖版海报）或 `Thumb`（横版缩略图）。
    - `mobile_spotlight_image`：仅 `view_type: spotlight` 可用，支持设为 `Primary`——手机竖屏访问顶部焦点轮播时自动改用高清竖版海报（保留 Logo），桌面/平板/电视端仍保持 16:9 横版背景图。
    - `card_size_offset`：卡片大小微调，范围 `-2` 到 `2`。
    - `scroll_direction`：滚动方向，支持 `Horizontal` 或 `Vertical`。
    - `display_modes`：限制生效的客户端类型，可组合 `mobile`、`desktop`、`tv`；留空表示全端生效。
    - `refresh_interval_ms`：客户端自动刷新间隔（毫秒，最小 `10000`）。
    - `sort_by` / `sort_order` / `is_played`：首页分区默认排序与已播过滤（例如 `sort_by: Random` 可配合 Emby 4.10 `RandomSeed` 实现翻页稳定、刷新换一批的随机推荐）。

电视剧入口默认显示整部剧，使用原条目 ID 打开季和分集。虚拟列表及「最新添加」始终展开条目。原生 Emby 入口继续支持合集分组。客户端在虚拟库中选择与配置冲突的同类筛选时会收到 HTTP 400。Emby 在限定合集范围后用 `Ids` 查成员可能返回空，单条详情仍使用原条目 ID。

### 从旧配置迁移

保持每个入口的 `name`、`collection_type` 和 `image`。原 `resource_type: collection` 和 `resource_id: 8960` 改为 `source: {type: collection_members, id: "8960"}`。原 `resource_type: tag` 和 `resource_id: 10247` 改为填写上例中 `source.type: library`、经核对的原生库 ID 和 `source.filter: {type: tag, id: "10247"}`。流派、工作室和演员使用同样的配置方式。

升级镜像时同时更换配置，启动时会拒绝旧资源字段。回退时使用旧镜像及对应的旧配置。

## 构建与运行

### 本地（Go 方式）

1. 安装 Go 1.23 或更高版本
2. 安装依赖：
   ```bash
   go mod tidy
   ```
3. 编译：
   ```bash
   go build -o emby-virtual-lib .
   ```
4. 运行：
   ```bash
   ./emby-virtual-lib
   ```

### Docker

1. 构建镜像：
   ```bash
   docker build -t emby-virtual-lib .
   ```
2. 运行容器：
   ```bash
   docker run -d -p 8000:8000 --name emby-virtual-lib emby-virtual-lib
   ```

## Docker Compose 部署

你可以使用 Docker Compose 更方便地管理和部署 emby-virtual-lib 服务。以下是一个示例 `docker-compose.yml` 文件：

```yaml
version: '3.8'
services:
  emby-virtual-lib:
    image: ghcr.io/ekkog/emby-virtual-lib:main
    container_name: emby-virtual-lib
    ports:
      - "8000:8000"
    volumes:
      - ./config.yaml:/app/config.yaml
      - ./images:/app/images
    restart: unless-stopped
```

### 使用步骤

1. 确保 `config.yaml` 和 `images` 目录已在项目根目录下准备好。
2. 构建并启动服务：
   ```bash
   docker compose up -d
   ```
3. 查看日志：
   ```bash
   docker compose logs -f
   ```
4. 停止服务：
   ```bash
   docker compose down
   ```

### 说明

- `volumes` 用于挂载本地的配置文件和图片目录到容器内，便于自定义和持久化。
- `restart: unless-stopped` 保证服务异常退出后自动重启。
- 如需自定义端口或其他参数，可自行修改 `docker-compose.yml`。

## Nginx 反向代理示例

只将需要修改的 API 反代到本程序，其他 API 直接转发到原 Emby 服务器：

```nginx
upstream emby_virtual_lib {
    server 127.0.0.1:8000;
}

upstream emby_origin {
    server 192.168.33.120:8096;
}

server {
    listen 80;
    server_name your.domain.com;

        # 只将 /emby/Users/<id>/Views、/HomeSections、/Sections/.../Items、/Items、/Items/Latest 等需要 hook 的 API 反代到 emby-virtual-lib
        location ~* /Users/[^/]+/(Views|HomeSections|Sections/[^/]+/Items|Items|Items/Latest) {
                proxy_pass http://emby_virtual_lib;
                proxy_redirect          off;
                proxy_buffering         off;
                proxy_set_header        Host                    $host;
                proxy_set_header        X-Real-IP               $remote_addr;
                proxy_set_header        X-Forwarded-For         $proxy_add_x_forwarded_for;
                proxy_set_header        X-Forwarded-Protocol    $scheme;
        }

        # 只将图片 hook 到 emby-virtual-lib
        location ~ /Items/[^/]+/Images/Primary {
                proxy_pass http://emby_virtual_lib;
                proxy_redirect          off;
                proxy_buffering         off;
                proxy_set_header        Host                    $host;
                proxy_set_header        X-Real-IP               $remote_addr;
                proxy_set_header        X-Forwarded-For         $proxy_add_x_forwarded_for;
                proxy_set_header        X-Forwarded-Protocol    $scheme;
        }

	location / {
		proxy_pass http://emby_origin;
                proxy_redirect          off;
                proxy_buffering         off;
                proxy_set_header        Host                    $host;
                proxy_set_header        X-Real-IP               $remote_addr;
                proxy_set_header        X-Forwarded-For         $proxy_add_x_forwarded_for;
                proxy_set_header        X-Forwarded-Protocol    $scheme;
	}
}
```

## 常见问题

**Q: 虚拟媒体库的 ID 如何生成？**\
A: ID 是媒体库名称的 FNV-1a 哈希值（字符串）。

**Q: 支持哪些图片格式？**\
A: 只要 Go 的 `os.ReadFile` 能读取并作为字节流返回的图片格式都支持（如 PNG、JPG 等）。

**Q: 如何添加或删除媒体库？**\
A: 编辑 `config.yaml`，然后重启程序或容器。

**Q: 如何查看日志？**\
A: 程序日志输出到标准输出。Docker 方式可用 `docker logs emby-virtual-lib` 查看。

## 推荐 Cirvel

在用 Plex 的话，推荐了解 [Cirvel](https://cirvel.tidewren.com)，为 Plex 带来 STRM 直连播放、虚拟库、媒体信息补全、片头片尾优化、演职人员中文化、拼音排序与中文搜索，让播放与媒体库管理更顺手。本仓库的 Plex 插件在配置页中也提供了 Cirvel 入口。

[![Cirvel 管理面板的仪表板，列出正在播放的会话、播放的版本与传输方式](https://cirvel.tidewren.com/shots/dashboard.webp)](https://cirvel.tidewren.com)

## License

MIT
