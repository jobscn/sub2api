# Sub2API 主机 I/O 诊断工具

工具与 Docker 镜像独立。默认不启动、不安装系统服务、不改代理或 Sub2API 链路，不查询数据库、不抓包、不记录原始请求、聊天、图片、认证信息或 SQL。


## 0.2.29-d：直接在云服务器采样（推荐）

如果需要在重启后读取日志，请先确认采样器实际使用的 `/tmp` 路径在重启后仍会保留。用同一个 Linux 用户运行采样和分析：

```sh
sh cloud-diagnostics.sh capture --duration 1200
# 采样结束或服务器重启后：
sh cloud-diagnostics.sh analyze
# 复制或分析完旧日志后再清理：
sh cloud-diagnostics.sh clean
```

该入口默认用原有的 2 MiB 环形日志，只记录数值。不会自动部署、后台常驻或强制刷盘。若该目录在重启后仍保留，恢复后可读取已落盘的样本，最后还没写入磁盘的样本仍可能丢失。换另一个用户分析时会找不到原来的日志目录。下面的机外抓取是可选项，不需要 Windows。

## 可选：从另一台电脑运行，避免强制重启丢日志

Python 3（推荐 3.9+）和现有 SSH 别名即可。服务器也需要 Python 3。先确认你的 SSH 别名已能用现有凭据登录，不要把私钥交给工具。

在 Windows PowerShell（或 Linux/macOS 终端），进入解压目录，运行：

```text
python sub2api-io-capture.py my-server --duration 1200
```

Windows 可用 `py -3` 替代 `python`。把 `my-server` 换成现有 SSH 别名。默认每秒采一次，20 分钟停止；允许 Ctrl+C 提前停止。采样记录一行一写地留在运行这条命令的电脑临时目录 `sub2api-io`，不是服务器。整机强制重启不会清除机外已收到的数据；在采样时间窗内工具会重连，识别新启动，并在日志中保留断点。服务器已经不响应时，不能保证拿到最后一个尚未发出的样本。

容器按镜像识别；同类容器不唯一时不猜，可指定 `--app APP容器 --db DB容器 --proxy 代理容器`。启动时只查一次容器 PID；同一开机周期内单独重建容器时，旧监测对象可能不可用，需要另开一次采样。每次采集最多保存 8 MiB，新一轮会清除满 24 小时的旧采样文件；也可运行 `python sub2api-io-capture.py --clean-expired`。采样慢时会略过下一轮，不排队补采。采集不改数据库，也不需要在服务器部署常驻进程。

## 可选：在 Linux 服务器本机 /tmp 短存

```text
python3 sub2api-io-sample.py --ring --duration 1200
```

仅写当前用户专用的 `/tmp/sub2api-io-<uid>/sample.ndjson` 和 `sample.prev.ndjson`，两段合计最多 2 MiB，目录权限 0700、文件权限 0600。先复制日志再清理；下次运行会清理满 24 小时的文件，也可立即执行 `python3 sub2api-io-sample.py --clean`。不安装定时器，不承诺系统重启后本机 /tmp 仍存在。不要把服务器 /tmp 当作唯一取证点。正在执行的采样持有本机环形日志锁，清理不会与它同时写入。

## 离线分析

```text
python sub2api-io-analyze.py path/to/sample.jsonl
```

也可按从旧到新传多个文件（例如服务器的 previous、current）。报告用计数器差值，区分宿主机磁盘和容器 I/O；发现重启、漏采或计数器重置，不跨缺口算速率。用于检查主机可用内存、文件页重读、I/O 等待和主要读盘容器是否在同一时间窗变化。相关不是因果；数据不够就不归因。采样点的时间分辨率约一秒，不替代要求源代码级请求阶段耗时的后续应用指标。

工具用隔离 Linux 和模拟 SSH 断线/启动 ID 变化验证，未在生产安装或实测。生产开销会随主机状态变化。
