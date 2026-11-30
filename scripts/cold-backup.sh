#!/usr/bin/env bash
# 冷备份：把记忆本体打成一个包，**只读**，不改任何东西。
#
# 用在哪：任何会动记忆路径的操作之前（规整化/重新分桶/清理孤儿目录/
# 批量 mv/delete）。这些操作本身都是安全的（Git 里没有「移动」，
# 只有换名字），但「安全」是推理，备份是事实。先有事实再动手。
#
# 备份的是 repos/（记忆本体，含全部历史）。vectors/ 不进包：
# 它是从正文算出来的缓存，删掉会自动重建，包进去只是让包大 351 MB。
#
# 用法：
#   scripts/cold-backup.sh [输出目录]
# 默认输出到 ~/.zero-memcp/backups/
set -euo pipefail

SRC="${ZERO_MEMCP_DATA:-$HOME/.zero-memcp/data}"
DEST="${1:-$HOME/.zero-memcp/backups}"
STAMP="$(date +%Y%m%d-%H%M%S)"
OUT="$DEST/zero-memcp-repos-$STAMP.tar.gz"

[ -d "$SRC/repos" ] || { echo "找不到记忆仓库：$SRC/repos" >&2; exit 1; }

mkdir -p "$DEST"

# 先算这份备份要占多少，再确认磁盘放得下。
NEED_KB=$(du -sk "$SRC/repos" | awk '{print $1}')
FREE_KB=$(df -k "$DEST" | awk 'NR==2 {print $4}')
if [ "$FREE_KB" -lt "$NEED_KB" ]; then
  echo "磁盘不够：需要 ${NEED_KB}KB，剩余 ${FREE_KB}KB（${DEST}）" >&2
  echo "仓库本身是高度可压缩的文本（git 对象已压缩），实际包通常远小于此。"
  echo "换一个输出目录，或先清理磁盘。" >&2
  exit 1
fi

echo "备份 ${SRC}/repos → ${OUT}"
echo "（tar 会读全部文件，请勿同时运行写入密集的任务）"

# --warning=no-file-changed：备份期间若有写入，tar 会警告并以 1 退出。
# 那不是失败——包已经写完，只是核对时文件又变了。备份本就该在
# 写入停止时做；这里不把「有写入」误报成「备份失败」。
tar -czf "$OUT" -C "$SRC" repos \
  --warning=no-file-changed 2>/dev/null || rc=$?
if [ "${rc:-0}" -gt 1 ]; then
  echo "打包失败（tar 退出码 ${rc}）" >&2
  exit "$rc"
fi

# 立刻验一次：能列目录才算真的可读，不是「命令没报错」。
if ! tar -tzf "$OUT" > /dev/null 2>&1; then
  echo "包写出来了但读不开：${OUT}" >&2
  exit 1
fi

SIZE=$(du -sh "$OUT" | awk '{print $1}')
COUNT=$(tar -tzf "$OUT" | wc -l | tr -d ' ')
echo "完成：${OUT}（${SIZE}，${COUNT} 个条目，已验可读）"
echo "恢复方式：tar -xzf ${OUT} -C <目标 data 目录>"