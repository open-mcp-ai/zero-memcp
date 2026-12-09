package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestArgsArgTakesBothShapes 钉住 MCP 层 args 的两种形状。
//
// 定死成 []string 的代价是 `args: {"q":…}` 在 JSON 解码那一步就死，
// 而调用方写的是一个完全合理的形状——报错还说的是 Go 结构体字段名，
// 调用方看了不知道该改什么。
func TestArgsArgTakesBothShapes(t *testing.T) {
	pos, vars, err := readArgsArg(json.RawMessage(`["first","second"]`), nil)
	if err != nil {
		t.Fatalf("list form: %v", err)
	}
	if len(pos) != 2 || pos[0] != "first" || pos[1] != "second" {
		t.Fatalf("list form gave %q", pos)
	}
	if len(vars) != 0 {
		t.Fatalf("list form should not touch vars, got %v", vars)
	}

	_, vars, err = readArgsArg(json.RawMessage(`{"q":"问","a":"答","t":["链1","链2"]}`), nil)
	if err != nil {
		t.Fatalf("object form: %v", err)
	}
	if vars["q"] != "问" || vars["a"] != "答" {
		t.Fatalf("object form gave %v", vars)
	}
	// 非字符串值取紧凑 JSON：t 是数组，调用方引用它时拿到的必须是 JSON。
	if vars["t"] != `["链1","链2"]` {
		t.Fatalf("array value should be compact JSON, got %q", vars["t"])
	}
}

// TestArgsArgRejectsPositionalNames 钉住纯数字 key 的拒绝。
//
// $1 是位置引用。一个叫 "1" 的名字没有任何引用能到达它，静默接受等于
// 接受一个永远不生效的值——调用方会以为它生效了。
func TestArgsArgRejectsPositionalNames(t *testing.T) {
	_, _, err := readArgsArg(json.RawMessage(`{"1":"x"}`), nil)
	if err == nil {
		t.Fatal("a numeric key must be rejected")
	}
	if !strings.Contains(err.Error(), "positional") {
		t.Fatalf("error should say why: %v", err)
	}
}

// TestBagPayloadOnlyForRound 钉住「整张表即载荷」的边界。
//
// 猜错的代价不对称：猜对了省一次拼串，猜错了把参数当正文写进库。
// 所以只有 round + 无引用 + 单句 + 对象这一种形状走这条路。
func TestBagPayloadOnlyForRound(t *testing.T) {
	obj := json.RawMessage(`{"q":"问"}`)
	if _, ok := bagPayload("round", obj); !ok {
		t.Fatal("cmd=round with an object bag must be taken as the payload")
	}
	if _, ok := bagPayload("round weft@main", obj); !ok {
		t.Fatal("round <tree> with an object bag must also work")
	}
	if _, ok := bagPayload("round weft@main:record/ --session s1", obj); !ok {
		t.Fatal("flags after round do not make the bag ambiguous")
	}
	for _, bad := range []string{"put", "round $1", "round; recall x", "recall", "recall round"} {
		if _, ok := bagPayload(bad, obj); ok {
			t.Fatalf("%q must not be treated as a bag payload", bad)
		}
	}
	// 数组不走这条路：位置值的个数与含义只有动词知道。
	if _, ok := bagPayload("round", json.RawMessage(`["q","a"]`)); ok {
		t.Fatal("an array must not be taken as a bag payload")
	}
	if _, ok := bagPayload("round", json.RawMessage(`{}`)); ok {
		t.Fatal("an empty object carries nothing")
	}
}
