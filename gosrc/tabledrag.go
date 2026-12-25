package main

import (
	"strings"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

// dragState 记录程序列表的鼠标拖动排序状态。
type dragState struct {
	pending  bool // 鼠标已按下，尚未超过拖动阈值
	dragging bool // 正在拖动
	from     int  // 被拖动的行
	startX   int
	startY   int
	// target 是松开鼠标后的最终行号，拖动过程中随鼠标更新。
	target int
	lv     win.HWND // 拖动期间持有鼠标捕获的列表控件
}

// floorDiv 是向下取整的除法，b 必须为正数。
// 拖动时坐标可能为负，Go 的 / 对负数向零截断，不能直接用。
func floorDiv(a, b int) int {
	if a >= 0 {
		return a / b
	}
	return -((-a + b - 1) / b)
}

// dragThreshold 返回开始拖动前需要移动的最小像素数。
// 取系统「拖动阈值」的十分之一并至少 4 像素，避免手抖误触发。
func dragThreshold() int {
	return maxInt(4, int(win.GetSystemMetrics(win.SM_CXDRAG))/10)
}

// moveIndexForSlot 把插入位置 slot 换算为拖拽源行 from 的最终下标。
// slot 表示「插在第 slot 行之前」，取值 0..行数。
func moveIndexForSlot(from, slot int) int {
	if slot > from {
		return slot - 1
	}
	return slot
}

// slotAtY 根据鼠标纵坐标 y 计算插入位置（0..count，插在第 slot 行之前）。
//
// topIndex/topY 是当前第一个可见行的下标与上边界（含表头偏移），
// rowHeight 是行高。列表滚动后 topIndex 不再为 0，不能只用 y/行高。
func slotAtY(y, topIndex, topY, rowHeight, count int) int {
	if count <= 0 || rowHeight <= 0 {
		return 0
	}
	if y < topY {
		return clampInt(topIndex, 0, count)
	}
	offset := y - topY
	row := topIndex + offset/rowHeight
	if row >= count {
		return count
	}
	// 以行中心为界：鼠标在行的上半部分插在该行之前，下半部分之后。
	if offset%rowHeight < rowHeight/2 {
		return row
	}
	return row + 1
}

// clampInt 把 value 限制在 [lo, hi] 内。
func clampInt(value, lo, hi int) int {
	if value < lo {
		return lo
	}
	if value > hi {
		return hi
	}
	return value
}

// dragHighlightStyler 在拖动期间高亮目标行，提示松手后会落在哪里。
type dragHighlightStyler struct {
	w *mainWindow
}

func (s dragHighlightStyler) StyleCell(style *walk.CellStyle) {
	if !s.w.drag.dragging || s.w.drag.target == s.w.drag.from {
		return
	}
	if style.Row() == s.w.drag.target {
		style.BackgroundColor = walk.RGB(191, 219, 254)
	}
}

// ---------------------------------------------------------------- 拖动排序

// buildTableDrag 给程序列表挂上左键拖动排序。
//
// 按住某一行上下移动超过拖动阈值才进入拖动，避免与单击选中、
// 双击编辑冲突。拖动期间自行 SetCapture，鼠标移出列表框也能继续
// 收到移动消息；松开左键提交新顺序，Esc 取消。
func (w *mainWindow) buildTableDrag() {
	if w.table == nil {
		return
	}
	w.table.SetCellStyler(dragHighlightStyler{w: w})

	w.table.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton {
			return
		}
		// 只有一行或点在空白/表头上时不进入拖动，保留正常的选中行为。
		if w.model.RowCount() < 2 {
			w.drag = dragState{target: -1}
			return
		}
		index := w.table.IndexAt(x, y)
		if index < 0 {
			w.drag = dragState{target: -1}
			return
		}
		w.drag = dragState{
			pending: true,
			from:    index,
			startX:  x,
			startY:  y,
			target:  index,
		}
	})

	w.table.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		if !w.drag.pending && !w.drag.dragging {
			return
		}
		// 左键已经松开但没收到 MouseUp（例如在列表外松开），按结束处理。
		if win.GetKeyState(win.VK_LBUTTON) >= 0 {
			w.finishTableDrag(w.drag.from, w.drag.target, false)
			return
		}
		if w.drag.pending {
			dx := absInt(x - w.drag.startX)
			dy := absInt(y - w.drag.startY)
			if dx < dragThreshold() && dy < dragThreshold() {
				return
			}
			if !w.startTableDrag() {
				return
			}
		}
		w.updateTableDrag(y)
	})

	w.table.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton || (!w.drag.pending && !w.drag.dragging) {
			return
		}
		w.finishTableDrag(w.drag.from, w.drag.target, w.drag.dragging)
	})

	// Esc 取消拖动，不改变顺序。
	w.table.KeyDown().Attach(func(key walk.Key) {
		if key != walk.KeyEscape || (!w.drag.pending && !w.drag.dragging) {
			return
		}
		w.finishTableDrag(w.drag.from, w.drag.from, false)
	})
}

// startTableDrag 让 pending 状态进入真正的拖动状态。
// 找不到列表控件时放弃本次拖动并返回 false。
func (w *mainWindow) startTableDrag() bool {
	lv := normalListViewOf(w.table)
	if lv == 0 {
		w.drag = dragState{target: -1}
		return false
	}
	win.SetCapture(lv)
	w.drag.lv = lv
	w.drag.pending = false
	w.drag.dragging = true
	// 拖动时显示「四向移动」光标；每次移动都要重设，因为系统会随
	// WM_SETCURSOR 把它改回箭头。
	w.setDragCursor()
	w.updateTableDrag(w.drag.startY)
	return true
}

func (w *mainWindow) setDragCursor() {
	win.SetCursor(win.LoadCursor(0, win.MAKEINTRESOURCE(win.IDC_SIZEALL)))
}

func (w *mainWindow) resetDragCursor() {
	win.SetCursor(win.LoadCursor(0, win.MAKEINTRESOURCE(win.IDC_ARROW)))
}

// updateTableDrag 根据鼠标 y 计算目标插入位置、必要时滚动，并刷新高亮。
func (w *mainWindow) updateTableDrag(y int) {
	lv := w.drag.lv
	count := w.model.RowCount()
	if lv == 0 || count == 0 {
		return
	}
	topIndex := int(win.SendMessage(lv, win.LVM_GETTOPINDEX, 0, 0))
	if topIndex < 0 || topIndex >= count {
		topIndex = 0
	}
	var rect win.RECT
	if 0 == win.SendMessage(lv, win.LVM_GETITEMRECT, uintptr(topIndex), uintptr(unsafe.Pointer(&rect))) {
		return
	}
	topY := int(rect.Top)
	rowHeight := int(rect.Bottom - rect.Top)
	if rowHeight <= 0 {
		return
	}

	slot := slotAtY(y, topIndex, topY, rowHeight, count)
	target := moveIndexForSlot(w.drag.from, slot)

	// 鼠标靠近上下边缘时滚动，便于把行拖到长列表的另一端。
	// SetCapture 之后即使鼠标移出列表，坐标仍会送进来（可能为负）。
	var client win.RECT
	if win.GetClientRect(lv, &client) {
		if y < topY && topIndex > 0 {
			win.SendMessage(lv, win.LVM_ENSUREVISIBLE, uintptr(topIndex-1), 0)
		} else if y > int(client.Bottom)-rowHeight {
			visible := int(win.SendMessage(lv, win.LVM_GETCOUNTPERPAGE, 0, 0))
			if last := topIndex + visible; last < count {
				win.SendMessage(lv, win.LVM_ENSUREVISIBLE, uintptr(last), 0)
			}
		}
	}

	if target != w.drag.target {
		w.drag.target = target
		if w.table != nil {
			_ = w.table.Invalidate()
		}
	}
	w.setDragCursor()
}

// finishTableDrag 结束拖动。commit 为 true 且落点有效时提交新顺序。
func (w *mainWindow) finishTableDrag(from, target int, commit bool) {
	wasDragging := w.drag.dragging
	if wasDragging {
		win.ReleaseCapture()
		w.resetDragCursor()
	}
	w.drag = dragState{target: -1}
	if wasDragging && commit && target != from {
		w.moveProgram(from, target)
	}
	if w.table != nil && wasDragging {
		_ = w.table.Invalidate()
	}
}

// normalListViewOf 取 TableView 中实际显示数据行的列表子控件。
//
// walk 的 TableView 里有两个 SysListView32：一个用于冻结列（本项目
// 没有冻结列，宽度为 0），一个是正常列。拖动排序要用正常列，因此在
// 子窗口中按宽度挑最宽的那个。
func normalListViewOf(tv *walk.TableView) win.HWND {
	if tv == nil {
		return 0
	}
	parent := tv.Handle()
	if parent == 0 {
		return 0
	}
	var best win.HWND
	var bestWidth int32
	for child := win.GetWindow(parent, win.GW_CHILD); child != 0; child = win.GetWindow(child, win.GW_HWNDNEXT) {
		var buf [64]uint16
		n, err := win.GetClassName(child, &buf[0], len(buf))
		if err != nil || n <= 0 {
			continue
		}
		if !strings.EqualFold(windows.UTF16ToString(buf[:n]), "SysListView32") {
			continue
		}
		var rc win.RECT
		if !win.GetWindowRect(child, &rc) {
			continue
		}
		if width := rc.Right - rc.Left; width > bestWidth {
			bestWidth = width
			best = child
		}
	}
	return best
}

// absInt 求整数的绝对值。
func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// maxInt 返回两个整数中较大的一个。
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
