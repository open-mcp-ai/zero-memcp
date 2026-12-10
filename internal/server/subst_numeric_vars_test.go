package server

import "testing"

// 纯数字键的 vars 当位置参数用。
//
// 实测来源（2026-12-10，狗粮 Q8 超时）：模型写 cmd="grep $1" 配
// vars={"1":"卡52|肥鱼"}，被既有校验判成「传了没人用」而拒绝；同一题里
// 它先撞过内联 '|' 的语法拒绝。60 秒时限里两次白跑在试语法上。
func TestExpandArgsNumericVarsAsPositional(t *testing.T) {
	got, err := expandArgs("grep $1", map[string]string{"1": "卡52|肥鱼"}, nil)
	if err != nil {
		t.Fatalf("数字键应当被当成位置参数: %v", err)
	}
	if want := "grep " + encodePayload("卡52|肥鱼"); got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestExpandArgsNumericVarsMixed(t *testing.T) {
	got, err := expandArgs("grep $RE --scope $2", map[string]string{"RE": "a|b", "2": "p@main"}, nil)
	if err != nil {
		t.Fatalf("命名键与数字键应当共存: %v", err)
	}
	want := "grep " + encodePayload("a|b") + " --scope " + encodePayload("p@main")
	if got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

// args 与 vars 抢同一个位置是笔误：让既有的「传了没人用」报错指出来，
// 不要静默取一个。
func TestExpandArgsNumericVarsDoesNotOverrideArgs(t *testing.T) {
	_, err := expandArgs("grep $1", map[string]string{"1": "from-vars"}, []string{"from-args"})
	if err == nil {
		t.Fatal("同一个位置两边都给值应当报错")
	}
}

// 调用方的 map 不能被就地改动。
func TestExpandArgsDoesNotMutateVars(t *testing.T) {
	vars := map[string]string{"1": "x", "RE": "y"}
	if _, err := expandArgs("grep $1 $RE", vars, nil); err != nil {
		t.Fatalf("unexpected: %v", err)
	}
	if len(vars) != 2 {
		t.Errorf("vars 被就地改动了: %v", vars)
	}
}

// "0" 与前导零不是位置参数写法。
func TestDecimalKey(t *testing.T) {
	for k, want := range map[string]bool{"1": true, "12": true, "0": false, "01": false, "": false, "a": false, "1a": false} {
		_, ok := decimalKey(k)
		if ok != want {
			t.Errorf("decimalKey(%q) = %v, want %v", k, ok, want)
		}
	}
}
