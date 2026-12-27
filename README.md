# emos video upload

> [`emos`](https://emos.best) 的视频上传 `web` 版

# 使用

## 安装 `ffmpeg`

### debian

```bash
apt install ffmpeg
```

## 安装程序

```bash
mkdir /emos_video_upload
wget https://github.com/somebyteorg/emos_video_upload/releases/latest/download/linux_amd64
chmod +x linux_amd64
```

## 配置 `.env`

```bash
cp .env.example .env
```

修改里面的 `PASSWORD` `EMOS_TOKEN` `VIDEO_ROOT`

分片上传（Google Drive 与 R2）超时可通过 `UPLOAD_TIMEOUT` 单独调整，默认 `10m`（旧的 `R2_UPLOAD_TIMEOUT` 仍可作为别名使用）。

监听地址不是本机回环地址（如默认的 `0.0.0.0`）时，必须设置 `USERNAME` 和 `PASSWORD`，否则程序拒绝启动。

## 启动

```bash
tmux new -s emos_video_upload
./linux_amd64 server
```

## Docker 部署

```bash
cp .env.example .env   # 修改 PASSWORD、EMOS_TOKEN
# 修改 docker-compose.yml 里的视频目录挂载路径
docker compose up -d --build
```

## systemd 部署

参考 `deploy/emos-video-upload.service`，把程序与 `.env` 放到 `/opt/emos_video_upload` 后启用。

## 从源码构建

```bash
./build.sh                 # linux/amd64
GOARCH=arm64 ./build.sh    # linux/arm64
```

构建产物旁会生成 `.sha256` 校验文件。

## 其他

数据库结构升级会自动迁移，不需要删除 `dbdata`。雪碧图功能需要另外安装 Forge 并设置 `EMOS_FORGE_PATH`。

