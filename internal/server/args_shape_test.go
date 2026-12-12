package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// args 的两种形状由 termcp 的 ReadBag 定，这里钉住的是**我们怎么用它**。
//
// 早先 zero 侧手写了一份 readArgsArg，规则（两种形状、非字符串取紧凑
// JSON、数字键拒绝）与 termcp 完全一样。两份实现就是两条会漂的规则，
// 所以改为直接调用 ReadBag——这个测试确认那几条规则确实从它那里来。
func TestReadBagTakesBothShapes(t *testing.T) {
	_, pos, _, err := readBag(json.RawMessage(`["first","second"]`), nil)
	if err != nil {
		t.Fatalf("list form: %v", err)
	}
	if len(pos) != 2 || pos[0] != "first" || pos[1] != "second" {
		t.Fatalf("list form gave %q", pos)
	}
}

func TestReadBagObjectForm(t *testing.T) {
	_, pos, vars, err := readBag(json.RawMessage(`{"q":"问","a":"答","t":["链1","链2"]}`), nil)
	if err != nil {
		t.Fatalf("object form: %v", err)
	}
	if len(pos) != 0 {
		t.Fatalf("object form must not fill positions, got %q", pos)
	}
	if vars["q"] != "问" || vars["a"] != "答" {
		t.Fatalf("object form gave %v", vars)
	}
	// 非字符串值取紧凑 JSON：t 是数组，引用它时拿到的必须是 JSON。
	if vars["t"] != `["链1","链2"]` {
		t.Fatalf("array value should be compact JSON, got %q", vars["t"])
	}
}

// vars 的值可以是对象：一张表正是多片写入的形状。
//
// 只收 string 会在解码那一步就死，而调用方写的是完全合理的形状。
func TestReadBagVarsHoldObjects(t *testing.T) {
	_, _, vars, err := readBag(nil, map[string]any{
		"ROUND": map[string]any{"q.md": "问", "a.md": "答"},
	})
	if err != nil {
		t.Fatalf("vars with an object value: %v", err)
	}
	if vars["ROUND"] != `{"a.md":"答","q.md":"问"}` {
		t.Fatalf("object value should be compact JSON, got %q", vars["ROUND"])
	}
}

// 纯数字 key 被拒：$1 是位置引用，叫 "1" 的名字没有任何引用能到达。
func TestReadBagRejectsPositionalNames(t *testing.T) {
	_, _, _, err := readBag(json.RawMessage(`{"1":"x"}`), nil)
	if err == nil {
		t.Fatal("a numeric key must be rejected")
	}
	if !strings.Contains(err.Error(), "positional") {
		t.Fatalf("error should say why: %v", err)
	}
}
