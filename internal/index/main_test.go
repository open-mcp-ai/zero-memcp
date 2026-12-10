package index

// 整个包的测试要**在两种读取方式下都成立**。
//
// # 为什么不是给每个用例写两遍
//
// 快照读路径有三条：mmap、ReadAt、读进堆。三条共用同一套偏移计算，
// 所以它们之间唯一可能分叉的地方就是「字节拿没拿到、拿对没拿到」——
// 而那正是 diskindex 那几十个用例一直在验的东西（边界、越界、
// 倒排归属、词表顺序）。
//
// 与其把每个用例复制一份，不如把开关拨到底再跑一遍：`go test` 默认
// 走 mmap；设 ZM_TEST_NOMAP=1 就把整包切到 ReadAt。CI 两个都跑。
//
// 选 ReadAt 而不是读进堆作为第二档，因为前者是**生产上真会被用到**
// 的那条路（小内存机器、网络挂载），而后者只是兜底。
import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("ZM_TEST_NOMAP") != "" {
		SetNoMap(true)
	}
	os.Exit(m.Run())
}
