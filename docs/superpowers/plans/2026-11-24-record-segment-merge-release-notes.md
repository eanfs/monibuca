# 发版说明待办（录制多段合并，v5.4.1）

> 本文件是给发版人的清单草稿，合并完成后据此写正式 release notes。

## 新功能
- `mp4.record.autoresume.merge`：开启 `mp4.record.autoresume.enable` 后，因断流续录产生的多段录像在录制意图结束时自动合并为单文件（下载各段 → ffmpeg concat copy → 覆盖首段 → 删余段对象 → 更新 DB）。
  - 子项：`enable`（默认 true）、`maxconcurrent`（默认 1，全局串行）、`ffmpegpath`（默认 ffmpeg）、`tempdir`（默认系统临时目录）、`timeout`（默认 30m）、`settletimeout`（默认 10m）、`keepsegments`（默认 false）。

## 行为变化 / 必须写进说明
1. **只合并 `record.type: mp4`（progressive）**；`record.type: fmp4` 不合并（其 `end_time` 在录制中被周期性推进，不能作为定稿信号），保持多文件行为。
2. **分片录制（`fragment > 0`，API 默认 1 分钟）不会合并**：实现按录制配置**显式跳过**（`Fragment > 0` 不登记待合并），即使分片数恰好等于期望段数也不会被拼成单文件、不会删除分片行与对象。要合并请用 `"fragment":"0"`。
   - 同理，上一场会话的段由窗口守卫（`end_time > since` 与 `created_at <= until`）结构性排除，不参与本场合并。
3. **事件录像不参与合并**：`record_level: high`（重要事件、不可自动删除）的段一律跳过，避免删除不可删除的录像行与对象。
4. **编码参数不一致时跳过合并**：ffprobe 逐段比对 `codec_name/width/height/sample_rate/channels`，任一不一致即放弃（不写标记、不替换首段、不删余段、不改 DB）。**录制中途切换分辨率/编码的流，这一场不会合并**，保留多段。
   - 允许**某一侧编码为空**：纯视频摄像头（无 audio stream）与纯音频录像只要各段一致即可正常合并；一侧有值、另一侧为空视为不一致；**所有段两侧编码都为空**则不可验证，跳过并记 Warn。
5. **ffprobe 缺失时降级**：合并仍可进行，但参数比对退化为**仅比对 `record_streams` 中的 `audio_codec`/`video_codec` 字段**（不再逐段读容器参数），产物时长回退为各段 `end_time-start_time` 之和；只有 ffmpeg 缺失才整体停用合并。
6. **本地存储路径安全加固的行为变化**：
   - 未配置 `storage.local` 时本地根仍是进程 cwd（与历史一致），可正常删除与合并；
   - 但以文件系统根为存储根、或把存储根自身（空路径 / `.`）作为删除目标会被拒绝（`ErrInvalidObjectPath`）；
   - **生产部署建议显式配置绝对的 `storage.local.path` 目录**（而非依赖 cwd 默认值）：删除与本地合并只做「存储根内 + 非根自身」的校验，根为 cwd 意味着 `record_streams.file_path` 一旦被写坏到指向 cwd 内的文件（如数据库文件），删除操作不会额外拦截。
7. **多段合并的已知限制**：
   - 合并中途进程崩溃：保留多段，不自动重试；若首段已被替换但 DB 未提交，**进程内**会自动重登记待合并（最多 3 次 × 1 分钟，仍失败需人工按日志中的 `<首段>.merge.json` 处置）；**进程重启后不自动收敛**，需人工按该标记文件处置；
   - 收尾判据是「窗口内没有 `end_time` 为空的行」（最后一段完成 trailer 重写与上传入库）；一帧未收到的会话、被 `record.minduration` 丢弃的碎片不会阻塞合并，同一会话内 `ErrDiscard` 重录产生的额外已定稿段也会一并合并；
   - **开片入库失败**（`db save RecordStream` 超时/报错，由延迟闭包以 INSERT 补写）时该行的 `created_at` 是补写时刻：若补写晚于窗口上界 `until`，该段会被本场窗口排除；若同时是本场最后一段，合并可能先于补写完成，最终留下合并文件 + 该段文件两个文件（数据不丢）。
   - 标记文件与 `record_streams` 不一致时合并记 Error 并跳过，需人工删除 `<首段>.merge.json` 后等待下一次合并；
   - 不做跨节点合并；时间轴空档不还原；
   - 合并期间同流的第二场待合并条目会保留重试，单流最多 8 条；
   - `merge.timeout` 不硬中断上传阶段（上传使用独立 context）。
8. **待合并条目是纯内存态**：`/api/restart` 会丢失，该场录像保持多段，直到同流下一次录制意图结束才可能重新登记。
9. **ffmpeg 不在 PATH 时启动 Warn 一次并停用合并**（不影响录制）；**ffprobe 单独缺失不会停用合并**，只把参数比对退化为 DB 编码字段比对、时长校验退化为各段之和（见第 5 条）。
10. **段尚未上传成功时不会立即合并**：本次收集到的段（按对象键精确匹配）在 `upload_tasks` 中仍有 status≠成功且**仍会自动重试**（`retry_count < max_retries`）的记录时，待合并条目保留等待补传（`settletimeout` 内，续期上限 12 次），补传完成后再合并；同流其它场次或补传已耗尽的历史失败行不再阻塞。**收尾判据是「窗口内没有 `end_time` 为空的行」，不是段数等于续录会话数**：开片前就结束（一帧未收到）的会话与被 `record.minduration` 丢弃的碎片不留下行，不会被误判为「还差一段」；同一会话内 `ErrDiscard` 原地重录/开片失败重试留下的额外已定稿段会一并合并。**入队被确定性拒绝时条目立即删除**（编码/存储类型/目录不一致、编码字段全空、参数非法，同样的输入下一轮必然再失败）并留 Warn；暂时性拒绝（同流合并竞态、collect 瞬时失败、段集合变化、**窗口内仍有未定稿的段**）保留到下一轮，最迟到 `settletimeout` 放弃。下载阶段失败也会按重登记上限重试（3 次 × 1 分钟），避免网络抖动导致该场永不合并。
11. **合并仅在 local 与 s3 存储上生效**：oss/cos 后端未实现 `storage.Downloader`，合并会记一条 Warn 并跳过（录制与多段保留不受影响）。需要在对象存储上使用合并的部署请选择 s3 兼容存储。
12. **数据库为 `record_streams.stream_path` 新增单列索引，列类型固定为 `varchar(255)`**（GORM 自动命名，供合并/列表/下载按流查询使用）：启动时 AutoMigrate 自动创建。三点必须注意：
    - 索引必须自动命名而非显式名——`EventRecordStream` 嵌入 `RecordStream`，显式名会在两张表上冲突并使 SQLite 迁移失败（2026-11-26 真机实证，已加回归钉）；
    - 列类型必须显式 `varchar(255)`——MySQL 不能直接对 longtext 建索引，否则升级时 AutoMigrate 失败；
    - `utf8mb4` 下 255 字符 = 1020 字节：MySQL 5.7+ 默认 DYNAMIC 行格式可索引 3072 字节，没有问题；**仅 MySQL 5.6 及更早的 COMPACT 行格式（767 字节上限）会建索引失败**，这类老库请先在维护窗口升级行格式/版本，或临时把列宽改为 191。
    大表（千万行级 MySQL）首次升级会在启动阶段执行「改列类型 + 建索引」DDL（流路径实际长度远小于 255），建议安排在维护窗口并预留时间。

## 依赖 / 模板
- xde-installer 模板改动在新分支 `feat/monibuca-segment-merge-config`，基于 `fix/monibuca-record-io-config`；**依赖后者先合入**，否则模板里的 `autoresume.merge` 块无处安放。
- 模板内 `merge:` 块带注释「依赖 monibuca ≥ v5.4.1，旧镜像忽略」。

## 发版前人工验收

### 已完成（2026-11-26，一台 Linux 测试机 + MinIO）
- 场景：录 56s → 断流 40s → 续录 61s → 停止（`fragment:0`，S3 存储）。
- 结果：S3 上仅 1 个对象（27.9MB / 117.306s ≈ 两段之和，h264+aac）；`record_streams` 仅 1 条有效行（duration=117306ms，余段行软删除）；余段对象与 `<首段>.merge.json` 标记均已删除；本地 rec/s3tmp/tmp/pending 无残留。

### 仍待执行
- 合并进行中 `/api/restart`，确认合并进程在秒级中止、无 DB 关闭报错；
- 默认配置（无 `storage.local`）下 `/api/record/delete` 正常；
- **录制中途切换分辨率/编码**（如摄像头在续录前从 1280x720 切到 640x480），确认该场不合并、保留多段且 Original 段均在（编码参数守卫）。
