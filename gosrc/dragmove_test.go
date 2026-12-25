package main

import (
	"testing"
)

// 这一组测试保护程序列表的拖动排序：下标换算、模型重排，
// 以及顺序变化后配置与 Runner 列表必须保持一致。
// 不启动真实 GUI，只验证纯逻辑与数据结构。

// TestMoveIndexForSlot 验证插入位置到最终下标的换算。
func TestMoveIndexForSlot(t *testing.T) {
	cases := []struct {
		from, slot int
		want       int
	}{
		{0, 0, 0}, // 插在自己前面 = 不动
		{0, 1, 0}, // 插到自己之后（slot = from+1）= 不动
		{0, 2, 1}, // 从第 0 行拖到第 1 行
		{0, 3, 2}, // 拖到末尾
		{2, 0, 0}, // 拖到最前
		{2, 1, 1},
		{2, 2, 2}, // 插在自己前面 = 不动
		{2, 3, 2}, // 插在自己后面 = 不动
		{2, 4, 3},
	}
	for _, c := range cases {
		if got := moveIndexForSlot(c.from, c.slot); got != c.want {
			t.Errorf("moveIndexForSlot(from=%d, slot=%d) = %d, want %d",
				c.from, c.slot, got, c.want)
		}
	}
}

// TestSlotAtY 验证按行高与滚动位置计算插入位置。
func TestSlotAtY(t *testing.T) {
	// 表头占 20px，行高 20px，第一行可见，共 5 行。
	const topIdx0, topY0, rowH, count = 0, 20, 20, 5
	cases := []struct {
		name string
		y    int
		want int
	}{
		{"表头上方", topY0 - 1, 0},
		{"第 0 行上半", topY0 + 5, 0},
		{"第 0 行中线", topY0 + 10, 1},
		{"第 0 行下半", topY0 + 15, 1},
		{"第 1 行上半", topY0 + 25, 1},
		{"第 3 行下半", topY0 + 3*rowH + 15, 4},
		{"最后一行下半", topY0 + (count-1)*rowH + 15, count},
		{"远超出底部", topY0 + 100*rowH, count},
	}
	for _, c := range cases {
		if got := slotAtY(c.y, topIdx0, topY0, rowH, count); got != c.want {
			t.Errorf("%s: slotAtY(y=%d) = %d, want %d", c.name, c.y, got, c.want)
		}
	}

	// 滚动后第一可见行是第 3 行，插入位置要加上 topIndex。
	if got := slotAtY(topY0+5, 3, topY0, rowH, count); got != 3 {
		t.Errorf("滚动到第 3 行：得 %d，want 3", got)
	}
	if got := slotAtY(topY0+15, 3, topY0, rowH, count); got != 4 {
		t.Errorf("滚动到第 3 行下半：得 %d，want 4", got)
	}
	// 鼠标拖到可见首行上方时不能插到 topIndex 之前。
	if got := slotAtY(topY0-30, 3, topY0, rowH, count); got != 3 {
		t.Errorf("拖到可见区上方：得 %d，want 3", got)
	}
}

// TestSlotAtYEdgeCases 验证空列表与非法行高不会除零。
func TestSlotAtYEdgeCases(t *testing.T) {
	if got := slotAtY(50, 0, 20, 20, 0); got != 0 {
		t.Errorf("空列表应返回 0，得 %d", got)
	}
	if got := slotAtY(50, 0, 20, 0, 5); got != 0 {
		t.Errorf("行高为 0 应返回 0，得 %d", got)
	}
}

// TestFloorDiv 验证负数向下取整（Go 的 / 会向零截断）。
func TestFloorDiv(t *testing.T) {
	cases := []struct{ a, b, want int }{
		{10, 3, 3},
		{9, 3, 3},
		{0, 3, 0},
		{-1, 3, -1},
		{-3, 3, -1},
		{-4, 3, -2},
		{-10, 3, -4},
	}
	for _, c := range cases {
		if got := floorDiv(c.a, c.b); got != c.want {
			t.Errorf("floorDiv(%d, %d) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// TestClampInt 验证区间截断。
func TestClampInt(t *testing.T) {
	if got := clampInt(-5, 0, 10); got != 0 {
		t.Errorf("clampInt(-5) = %d, want 0", got)
	}
	if got := clampInt(15, 0, 10); got != 10 {
		t.Errorf("clampInt(15) = %d, want 10", got)
	}
	if got := clampInt(4, 0, 10); got != 4 {
		t.Errorf("clampInt(4) = %d, want 4", got)
	}
}

// TestMoveSlice 验证切片移动语义：to 是移动后的最终下标。
func TestMoveSlice(t *testing.T) {
	base := []string{"A", "B", "C", "D"}
	cases := []struct {
		from, to int
		want     string
	}{
		{0, 3, "BCDA"},
		{3, 0, "DABC"},
		{0, 1, "BACD"},
		{1, 3, "ACDB"},
		{1, 2, "ACBD"},
		{2, 1, "ACBD"},
		{1, 1, "ABCD"},
	}
	for _, c := range cases {
		items := append([]string(nil), base...)
		items = moveSlice(items, c.from, c.to)
		got := ""
		for _, item := range items {
			got += item
		}
		if got != c.want {
			t.Errorf("moveSlice(from=%d, to=%d) = %s, want %s",
				c.from, c.to, got, c.want)
		}
		if len(items) != len(base) {
			t.Errorf("长度变化：%d -> %d", len(base), len(items))
		}
	}
}

// newDragTestWindow 构造一个只含模型与 Runner 的最小主窗口，用于拖动排序测试。
func newDragTestWindow(t *testing.T) (*mainWindow, []*Runner) {
	t.Helper()
	cfgs := []*ProgramConfig{
		{ID: "a", Name: "程序A", ExePath: "cmd.exe"},
		{ID: "b", Name: "程序B", ExePath: "cmd.exe"},
		{ID: "c", Name: "程序C", ExePath: "cmd.exe"},
	}
	w := &mainWindow{
		app:   &AppConfig{Programs: cfgs},
		model: &rowModel{},
	}
	runners := make([]*Runner, len(cfgs))
	for i, cfg := range cfgs {
		runners[i] = newRunner(cfg)
	}
	w.runners = runners
	w.model.rebuild(runners)
	w.current = runners[0]
	return w, runners
}

// runnerIDs 返回当前 runners 切片的 ID 顺序。
func runnerIDs(runners []*Runner) string {
	result := ""
	for _, r := range runners {
		result += r.Config().ID
	}
	return result
}

// configIDs 返回配置里的 ID 顺序。
func configIDs(programs []*ProgramConfig) string {
	result := ""
	for _, p := range programs {
		result += p.ID
	}
	return result
}

// modelIDs 返回列表模型里的 ID 顺序。
func modelIDs(model *rowModel) string {
	result := ""
	for i := 0; i < model.RowCount(); i++ {
		result += model.runnerAt(i).Config().ID
	}
	return result
}

// TestRowModelMove 验证模型行移动后的顺序与边界处理。
func TestRowModelMove(t *testing.T) {
	model := &rowModel{}
	runners := []*Runner{
		newRunner(&ProgramConfig{ID: "a"}),
		newRunner(&ProgramConfig{ID: "b"}),
		newRunner(&ProgramConfig{ID: "c"}),
		newRunner(&ProgramConfig{ID: "d"}),
	}
	model.rebuild(runners)
	if !model.move(0, 3) {
		t.Fatal("move(0, 3) 应成功")
	}
	if got := modelIDs(model); got != "bcda" {
		t.Errorf("move(0,3) 后顺序 = %s，want bcda", got)
	}
	if !model.move(3, 0) {
		t.Fatal("move(3, 0) 应成功")
	}
	if got := modelIDs(model); got != "abcd" {
		t.Errorf("move(3,0) 后顺序 = %s，want abcd", got)
	}

	// 原地、越界都返回 false，且内容不变。
	if model.move(1, 1) {
		t.Error("move(1,1) 应返回 false")
	}
	if model.move(-1, 2) {
		t.Error("move(-1,2) 应返回 false")
	}
	if model.move(0, 4) {
		t.Error("move(0,4) 应返回 false")
	}
	if got := modelIDs(model); got != "abcd" {
		t.Errorf("非法移动不应改变顺序，得 %s", got)
	}

	// 空模型。
	empty := &rowModel{}
	if empty.move(0, 0) {
		t.Error("空模型 move 应返回 false")
	}
}

// TestMoveProgramSyncsAllLists 验证拖动排序后模型、runners、配置三者一致，
// 且改动会写入配置文件。
func TestMoveProgramSyncsAllLists(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	w, _ := newDragTestWindow(t)

	if !w.moveProgram(0, 2) {
		t.Fatal("moveProgram(0, 2) 应成功")
	}
	if got := modelIDs(w.model); got != "bca" {
		t.Errorf("模型顺序 = %s，want bca", got)
	}
	if got := runnerIDs(w.runners); got != "bca" {
		t.Errorf("runners 顺序 = %s，want bca", got)
	}
	if got := configIDs(w.app.Programs); got != "bca" {
		t.Errorf("配置顺序 = %s，want bca", got)
	}
	// 当前选中的程序跟着被拖动的行移动。
	if w.current == nil || w.current.Config().ID != "a" {
		t.Errorf("current 应仍为程序A，实际 %v", w.current)
	}

	// 写盘后重新读取，顺序应保持。
	loaded := loadConfig()
	if got := configIDs(loaded.Programs); got != "bca" {
		t.Errorf("重新读取配置顺序 = %s，want bca", got)
	}

	// 反方向移动。
	if !w.moveProgram(2, 0) {
		t.Fatal("moveProgram(2, 0) 应成功")
	}
	if got := modelIDs(w.model); got != "abc" {
		t.Errorf("反向移动后模型顺序 = %s，want abc", got)
	}
	if got := configIDs(w.app.Programs); got != "abc" {
		t.Errorf("反向移动后配置顺序 = %s，want abc", got)
	}
}

// TestMoveProgramRejectsInvalid 验证非法下标不改变任何状态。
func TestMoveProgramRejectsInvalid(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	w, _ := newDragTestWindow(t)

	if w.moveProgram(1, 1) {
		t.Error("原地移动应返回 false")
	}
	if w.moveProgram(-1, 0) {
		t.Error("from 越界应返回 false")
	}
	if w.moveProgram(0, 3) {
		t.Error("to 越界应返回 false")
	}
	if got := modelIDs(w.model); got != "abc" {
		t.Errorf("非法移动后模型顺序 = %s，want abc", got)
	}
	if got := configIDs(w.app.Programs); got != "abc" {
		t.Errorf("非法移动后配置顺序 = %s，want abc", got)
	}
}

// TestMoveProgramKeepsSelectionSemantics 验证拖动后详情区仍指向原来的程序。
func TestMoveProgramKeepsSelectionSemantics(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())

	// 选中行就是被拖动的行。
	w, runners := newDragTestWindow(t)
	programB := runners[1]
	w.current = programB
	if !w.moveProgram(1, 0) {
		t.Fatal("moveProgram(1, 0) 应成功")
	}
	if w.current != programB {
		t.Error("current 应仍指向程序B")
	}
	if got := modelIDs(w.model); got != "bac" {
		t.Errorf("模型顺序 = %s，want bac", got)
	}

	// 选中行不是被拖动的行：重排后仍指向同一个程序，下标顺移。
	w2, runners2 := newDragTestWindow(t)
	programA := runners2[0]
	w2.current = programA
	if !w2.moveProgram(1, 2) {
		t.Fatal("moveProgram(1, 2) 应成功")
	}
	if w2.current != programA {
		t.Error("current 应仍指向程序A")
	}
	if got := modelIDs(w2.model); got != "acb" {
		t.Errorf("模型顺序 = %s，want acb", got)
	}
}

// TestShiftIndexForMove 验证其它行在移动后的下标变化。
func TestShiftIndexForMove(t *testing.T) {
	cases := []struct {
		name            string
		index, from, to int
		want            int
	}{
		{"被拖动的行", 0, 0, 3, 3},
		{"向后移动：区间内减一", 2, 0, 3, 1},
		{"向后移动：区间外不变", 4, 0, 3, 4},
		{"向前移动：区间内加一", 1, 3, 0, 2},
		{"向前移动：区间外不变", 4, 3, 0, 4},
		{"原地", 2, 2, 2, 2},
	}
	for _, c := range cases {
		if got := shiftIndexForMove(c.index, c.from, c.to); got != c.want {
			t.Errorf("%s: shiftIndexForMove(%d,%d,%d) = %d, want %d",
				c.name, c.index, c.from, c.to, got, c.want)
		}
	}
}

// TestDragThreshold 验证拖动阈值在合理范围内（不能为负，也不能太大）。
func TestDragThreshold(t *testing.T) {
	value := dragThreshold()
	if value < 4 || value > 20 {
		t.Errorf("dragThreshold() = %d，应在 4~20 之间", value)
	}
}
