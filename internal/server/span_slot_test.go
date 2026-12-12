package server

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"github.com/open-mcp-ai/zero-memcp/internal/manifest"
)

// 当 SKILL.md 声明了 span 时，写入必须落在「日期/数字槽/文件名」三级路径下。
//
// 理由：
//   - 单目录文件数决定 tree 对象大小（不可变结构，写一次重写一次）
//   - 实测 thought/2026-11-11 = 3006 文件 / 163 KB，一天两千条写入
//     就是 300 MB 的 tree 反复重写
//   - 槽位按当天秒数除以 span 纯函数推导，给定时间就能算，不影响可读性
func TestSpanSlotSubdivision(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "boss", Cap: "rwx"})

	// 给项目种一份带 span: 10m 的 SKILL.md（100755 模式，规则）
	skill := `---
name: zero
write:
  layout: date
  span: 10m
---
# 规则`
	repo, err := srv.projects.Ensure("blackegg/me")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Write("zero", "SKILL.md", []byte(skill), gitstore.ModeRule); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Commit("zero", "set-span"); err != nil {
		t.Fatal(err)
	}
	// Reload 让服务端重解析 SKILL.md 里的 policy
	if err := srv.Reload(); err != nil {
		t.Fatal(err)
	}

	// 写入一条，观察路径形状
	out, err := callMCP(t, srv, tok, "put blackegg/me -- 槽位测试记忆")
	if err != nil {
		t.Fatal(err)
	}

	// 路径必须形如：2026-11-19/XXX/HHMMSS.uuuuuu-seq-local.md
	// 其中 XXX 是三位数字槽号（000 ~ 143）
	today := time.Now().Format("2006-01-02")
	idx := strings.Index(out, today+"/")
	if idx < 0 {
		t.Fatalf("路径缺少当天日期：%s", out)
	}

	after := out[idx+len(today)+1:]
	parts := strings.Split(after, "/")
	if len(parts) < 2 {
		t.Fatalf("路径没有分槽（期望 日期/槽号/文件名，实际: %s）", out)
	}
	slot := parts[0]
	if len(slot) != 3 {
		t.Fatalf("槽号应为三位数字，实际 %q", slot)
	}
	for _, c := range slot {
		if c < '0' || c > '9' {
			t.Fatalf("槽号必须是全数字，实际 %q", slot)
		}
	}

	// 验证时间依然能被 sliceAtTime 正确解析（不丢事件时间）
	fields := strings.Fields(out)
	var fullPath string
	for _, f := range fields {
		if strings.Contains(f, today) {
			fullPath = strings.Trim(f, "(),")
			break
		}
	}
	if fullPath == "" {
		t.Fatalf("没找到完整路径：%s", out)
	}

	parsedTime := sliceAtTime("无 frontmatter 正文", fullPath)
	if parsedTime == 0 {
		t.Fatalf("新路径无法被 sliceAtTime 识别：%s", fullPath)
	}
	// 文件名里带 HHMMSS.微秒，所以时间能精确到写入那一刻——不是只到
	// 槽起点。要钉的是「解析出来的时刻落在这一槽里」：槽号 × 槽宽 是
	// 下界，+槽宽 是上界。只钉下界会漏掉「槽号算错但时刻看着像」的情形。
	slotNum, _ := strconv.Atoi(slot)
	dayMidnight, _ := time.ParseInLocation("2006-01-02", today, time.Local)
	slotStart := dayMidnight.Add(time.Duration(slotNum) * manifest.DefaultSpan).Unix()
	slotEnd := slotStart + int64(manifest.DefaultSpan.Seconds())
	if parsedTime < slotStart || parsedTime >= slotEnd {
		t.Fatalf("从新路径抽出的时间 %s 不在槽 %s 的 [%s, %s) 里",
			time.Unix(parsedTime, 0).Format("15:04:05"), slot,
			time.Unix(slotStart, 0).Format("15:04:05"),
			time.Unix(slotEnd, 0).Format("15:04:05"))
	}
	// 而且它必须落在「最近这一槽」里，否则日期/槽号算错了方向
	// （写成负数或跨天）也不会被发现。
	if d := time.Now().Unix() - parsedTime; d < -60 || d > int64(manifest.DefaultSpan.Seconds())+60 {
		t.Fatalf("这一槽与此刻相差 %d 秒，超出一个槽宽", d)
	}
}

// span 只决定槽有多宽，不能关掉分槽。
//
// 这条测试原来断言的是「没声明 → 不分槽」，后来改成「span: 0s → 不分槽」。
// 两次都错在同一个地方：把一件必须成立的事做成了开关。
// 单目录文件数实测涨到 6514，Git 的 tree 是不可变对象——不分槽就是每次
// 写 200 字节、重写整张表。所以这里断言的是：无论 span 写什么，
// 路径都必须是三级。
func TestSpanCannotDisableBucketing(t *testing.T) {
	for _, span := range []string{"10m", "1h", "0s", "-5m", "garbage"} {
		p := manifest.Parse("p", []byte("---\nwrite:\n  span: "+span+"\n---\n"))
		if p.Span <= 0 {
			t.Fatalf("span: %s 解析出 %v，槽宽必须为正（不分槽不是可选项）", span, p.Span)
		}
	}
}
