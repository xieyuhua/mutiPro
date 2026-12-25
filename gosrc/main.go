package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lxn/walk"
	dcl "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
)

// maxLogUICchars 限制日志控件里保留的字符数，避免长跑后界面变卡。
const maxLogUICchars = 120000

// crashLog 把启动期错误写入文件，避免 GUI 程序闪退后无从排查。
// crashLog 把启动期错误写入文件，避免 GUI 程序闪退后无从排查。
// 使用 UTF-8 编码；用记事本或 VS Code 打开即可正常显示中文。
func crashLog(format string, args ...interface{}) {
	f, err := os.OpenFile(filepath.Join(os.TempDir(), "multipro-crash.log"),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, time.Now().Format("2006-01-02 15:04:05 ")+format+"\n", args...)
}

// programRow 是列表模型里的一行；直接引用 Runner，刷新时读实时状态。
type programRow struct {
	runner *Runner
}

// rowModel 提供「名称 / 状态 / PID」三列。walk 的 TableModel 按行读值，
// 定时刷新时只需发布 ItemChanged。
type rowModel struct {
	walk.TableModelBase
	rows []*programRow

	mu sync.Mutex
}

func (m *rowModel) RowCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.rows)
}

func (m *rowModel) Value(row, col int) interface{} {
	m.mu.Lock()
	r := m.rows[row].runner
	m.mu.Unlock()

	switch col {
	case 0:
		return r.Config().Name
	case 1:
		return r.State().String()
	case 2:
		if pid := r.PID(); pid > 0 {
			return strconv.Itoa(pid)
		}
		return ""
	case 3:
		if label := r.Config().ScriptLabel(); label != "可执行文件" {
			return label
		}
		return ""
	case 4:
		return r.ScheduleSummary()
	}
	return ""
}

// Image 实现 walk.ImageProvider：列表首列显示目标程序自带的图标。
// 图标按 exe 路径缓存，避免每次重绘都读盘。
func (m *rowModel) Image(index int) interface{} {
	m.mu.Lock()
	if index < 0 || index >= len(m.rows) {
		m.mu.Unlock()
		return nil
	}
	r := m.rows[index].runner
	m.mu.Unlock()
	return programIcon(r.Config())
}

func (m *rowModel) runnerAt(index int) *Runner {
	m.mu.Lock()
	defer m.mu.Unlock()
	if index < 0 || index >= len(m.rows) {
		return nil
	}
	return m.rows[index].runner
}

func (m *rowModel) indexOf(r *Runner) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, row := range m.rows {
		if row.runner == r {
			return i
		}
	}
	return -1
}

// rebuild 用新的 Runner 列表替换模型内容。
func (m *rowModel) rebuild(runners []*Runner) {
	m.mu.Lock()
	m.rows = make([]*programRow, len(runners))
	for i, r := range runners {
		m.rows[i] = &programRow{runner: r}
	}
	m.mu.Unlock()
	m.PublishRowsReset()
}

// insert 在列表末尾追加一行，不触碰已有行。
func (m *rowModel) insert(r *Runner) {
	m.mu.Lock()
	index := len(m.rows)
	m.rows = append(m.rows, &programRow{runner: r})
	m.mu.Unlock()
	m.PublishRowsInserted(index, index)
}

// replace 把指定位置的 Runner 换成新的，其余行保持不变。
func (m *rowModel) replace(index int, r *Runner) {
	m.mu.Lock()
	if index < 0 || index >= len(m.rows) {
		m.mu.Unlock()
		return
	}
	m.rows[index] = &programRow{runner: r}
	m.mu.Unlock()
	m.PublishRowChanged(index)
}

// removeAt 删除指定行。
func (m *rowModel) removeAt(index int) {
	m.mu.Lock()
	if index < 0 || index >= len(m.rows) {
		m.mu.Unlock()
		return
	}
	m.rows = append(m.rows[:index], m.rows[index+1:]...)
	m.mu.Unlock()
	m.PublishRowsRemoved(index, index)
}

// move 把 from 行移到 to 行（to 为移动后的最终位置）。
//
// 走「发布两段重排」而不是 RowsReset：RowsReset 会清空当前选中项再回填，
// 拖动时列表会闪一下。这里用删除 + 插入两条通知，walk 会自动修正当前索引，
// 选中项始终跟着被拖的那一行。
func (m *rowModel) move(from, to int) bool {
	m.mu.Lock()
	if from < 0 || from >= len(m.rows) || to < 0 || to >= len(m.rows) || from == to {
		m.mu.Unlock()
		return false
	}
	m.rows = moveSlice(m.rows, from, to)
	m.mu.Unlock()

	m.PublishRowsRemoved(from, from)
	m.PublishRowsInserted(to, to)
	return true
}

// moveSlice 把 items[from] 移到最终位置 to，返回同一底层数组。
// 调用方需保证 0 <= from, to < len(items)。
func moveSlice[T any](items []T, from, to int) []T {
	if from == to {
		return items
	}
	item := items[from]
	if from < to {
		copy(items[from:to], items[from+1:to+1])
	} else {
		copy(items[to+1:from+1], items[to:from])
	}
	items[to] = item
	return items
}

func (m *rowModel) publishAll() {
	m.mu.Lock()
	count := len(m.rows)
	m.mu.Unlock()
	if count == 0 {
		return
	}
	m.PublishRowsChanged(0, count-1)
}

// mainWindow 持有全部界面控件和运行状态。
type mainWindow struct {
	app *AppConfig

	// 窗口与控件
	mw    *walk.MainWindow
	table *walk.TableView

	// 菜单动作。
	actionAdd     *walk.Action
	actionEdit    *walk.Action
	actionRemove  *walk.Action
	actionStart   *walk.Action
	actionStop    *walk.Action
	actionRestart *walk.Action

	lblTitle       *walk.Label
	lblState       *walk.Label
	lblInfo        *walk.Label
	lblMeta        *walk.Label
	probeContainer *walk.Composite
	lblProbeHint   *walk.Label
	logEdit        *walk.TextEdit
	btnClearLog    *walk.PushButton
	tabs           *walk.TabWidget
	statusPage     *walk.TabPage

	lblAdmin     *walk.Label
	lblStatusBar *walk.Label

	// 菜单动作：勾选状态需要与配置同步。
	actionAutoStart *walk.Action
	actionMinimize  *walk.Action

	actionCrashNotify  *walk.Action
	actionCrashSound   *walk.Action
	actionCrashBalloon *walk.Action

	actionWeb         *walk.Action
	actionWebSettings *walk.Action

	actionLogToFile      *walk.Action
	actionLogKeep7       *walk.Action
	actionLogKeep30      *walk.Action
	actionLogKeep90      *walk.Action
	actionLogKeepForever *walk.Action

	tray      *walk.NotifyIcon
	trayShow  *walk.Action
	trayStart *walk.Action
	trayStop  *walk.Action
	trayExit  *walk.Action

	model   *rowModel
	runners []*Runner
	// runnersMu 保护 runners 切片本身。
	// 切片在 UI 线程增删，Web 服务在独立协程读取，
	// 不加锁会有数据竞争（切片头指针被替换时尤其危险）。
	runnersMu sync.RWMutex
	current   *Runner

	exiting       bool
	trayHintShown bool
	// windowSaveTimer 用于合并窗口位置变化后的写盘操作。
	windowSaveTimer *time.Timer
	// crashNotifiedAt 记录每个程序上次崩溃提醒的时间，用于冷却。
	crashNotifiedAt map[string]time.Time
	// notifier 负责把事件推送到企业微信 / 钉钉机器人。
	notifier *Notifier
	// notifySentAt 记录每个「程序+事件」上次成功入队的时间，用于冷却。
	notifySentAt map[string]time.Time
	// web 提供局域网管理页面，未启用时为 nil。
	web *webServer
	// drag 记录程序列表的鼠标拖动排序状态。
	drag dragState
	// reordering 在拖动重排期间为 true，让 onTableSelection 忽略
	// walk 自动发出的临时索引变化（删除行时会先设成 -1）。
	reordering bool
}

func main() {
	defer func() {
		if r := recover(); r != nil {
			crashLog("panic: %v\n%s", r, debug.Stack())
			walk.MsgBox(nil, "启动失败", fmt.Sprint(r), walk.MsgBoxIconError)
			os.Exit(1)
		}
	}()
	// 单实例：多开会让两个实例各自拉起同一批程序，造成端口冲突。
	// 提权重启时旧实例会先退出，这里等一下再尝试获取锁。
	if !acquireSingleInstanceWithRetry(3 * time.Second) {
		if activateExistingInstance() {
			crashLog("已有实例在运行，已激活其窗口")
		} else {
			walk.MsgBox(nil, windowTitle,
				"已经有一个 MultiPro 在运行，请使用任务栏或托盘中的窗口。",
				walk.MsgBoxIconInformation)
		}
		os.Exit(0)
	}
	defer releaseSingleInstance()

	w := &mainWindow{app: loadConfig()}
	// 旧版本配置缺少新字段时 loadConfig 会补上默认值。
	// 立刻回写一次，让磁盘内容与内存一致，避免「菜单已勾选但
	// 配置文件里没有该字段」的困惑。
	if err := w.app.save(); err != nil {
		crashLog("回写配置失败：%v", err)
	}
	if err := w.buildUI(); err != nil {
		crashLog("buildUI: %v", err)
		walk.MsgBox(nil, "启动失败", err.Error(), walk.MsgBoxIconError)
		os.Exit(1)
	}
	w.notifier = newNotifier()
	w.web = newWebServer(w)
	w.buildRunners()
	w.buildTray()
	w.startWebIfEnabled()

	// 恢复上次的窗口位置（首次启动或无有效记录时保持默认居中）。
	applyWindowState(w.mw, loadWindowState())

	w.applyAutoStartFromConfig()
	w.refreshDetail()

	if w.hasArg("--minimized") {
		// 开机自启：只留托盘。walk 里通过隐藏主窗口实现。
		w.mw.Hide()
	}
	w.startAutoPrograms()
	w.startTimers()

	w.mw.Run()
}

func (w *mainWindow) hasArg(flag string) bool {
	for _, arg := range os.Args[1:] {
		if arg == flag {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- UI 构建

func (w *mainWindow) buildUI() error {
	mw := &w.mw
	w.model = &rowModel{}

	err := dcl.MainWindow{
		AssignTo: mw,
		Title:    windowTitle,
		Icon:     appIcon(),
		MinSize:  dcl.Size{Width: 940, Height: 640},
		Size:     dcl.Size{Width: 1060, Height: 720},
		Layout:   dcl.VBox{MarginsZero: true, SpacingZero: true},
		// 所有操作都放在菜单栏和列表右键菜单里，不再占用顶部空间。
		MenuItems: w.buildMenuItems(),
		Children: []dcl.Widget{
			dcl.HSplitter{
				StretchFactor: 1,
				HandleWidth:   4,
				Children: []dcl.Widget{
					// ---- 左侧：程序列表 ----
					dcl.Composite{
						Layout: dcl.VBox{Margins: dcl.Margins{Left: 4, Top: 4, Right: 2, Bottom: 4}, Spacing: 0},
						Children: []dcl.Widget{
							dcl.TableView{
								AssignTo:                 &w.table,
								Model:                    w.model,
								AlternatingRowBG:         true,
								ColumnsOrderable:         false,
								MultiSelection:           false,
								LastColumnStretched:      true,
								NotSortableByHeaderClick: true,
								MinSize:                  dcl.Size{Width: 360},
								Columns: []dcl.TableViewColumn{
									{Title: "名称", Width: 180},
									{Title: "状态", Width: 72},
									{Title: "PID", Width: 58},
									{Title: "类型", Width: 78},
									{Title: "定时", Width: 140},
								},
								OnCurrentIndexChanged: func() { w.onTableSelection() },
								OnItemActivated:       func() { w.editSelected() },
							},
						},
					},
					// ---- 右侧：标题条 + 选项卡 ----
					dcl.Composite{
						Layout: dcl.VBox{Margins: dcl.Margins{Left: 3, Top: 4, Right: 6, Bottom: 4}, Spacing: 4},
						Children: []dcl.Widget{
							// 单行标题：程序名、状态、PID/运行时长。
							// 不再占用独立分组，把高度留给下面的选项卡。
							dcl.Composite{
								Layout: dcl.HBox{
									Spacing:   10,
									Margins:   dcl.Margins{Left: 2, Top: 2, Right: 2, Bottom: 2},
									Alignment: dcl.AlignHNearVNear,
								},
								Children: []dcl.Widget{
									dcl.Label{
										AssignTo: &w.lblTitle,
										Text:     "未选择程序",
										Font:     dcl.Font{PointSize: 12, Bold: true},
									},
									dcl.Label{
										AssignTo: &w.lblState,
										Text:     "",
										Font:     dcl.Font{Bold: true},
									},
									dcl.HSpacer{},
									dcl.Label{
										AssignTo:  &w.lblInfo,
										Text:      "",
										TextColor: walk.RGB(71, 85, 105),
									},
								},
							},
							dcl.TabWidget{
								AssignTo:      &w.tabs,
								StretchFactor: 1,
								Pages: []dcl.TabPage{
									// ---- 日志页（默认显示）----
									{
										Title:  "运行日志",
										Layout: dcl.VBox{Spacing: 6},
										Children: []dcl.Widget{
											dcl.Composite{
												Layout: dcl.HBox{Spacing: 6},
												Children: []dcl.Widget{
													dcl.Label{
														AssignTo:  &w.lblMeta,
														Text:      "",
														TextColor: walk.RGB(100, 116, 139),
													},
													dcl.HSpacer{},
													dcl.PushButton{
														AssignTo:  &w.btnClearLog,
														Text:      "清空",
														MinSize:   dcl.Size{Width: 64},
														OnClicked: func() { w.clearCurrentLog() },
													},
													dcl.PushButton{
														Text:      "复制全部",
														MinSize:   dcl.Size{Width: 76},
														OnClicked: func() { w.copyCurrentLog() },
													},
												},
											},
											dcl.TextEdit{
												AssignTo:      &w.logEdit,
												ReadOnly:      true,
												HScroll:       true,
												VScroll:       true,
												MinSize:       dcl.Size{Height: 120},
												StretchFactor: 1,
												TextColor:     walk.RGB(226, 232, 240),
												Background:    dcl.SolidColorBrush{Color: walk.RGB(15, 23, 42)},
												Font:          dcl.Font{Family: "Consolas", PointSize: 9},
											},
										},
									},
									// ---- 状态页 ----
									{
										AssignTo: &w.statusPage,
										Title:    "运行状态",
										Layout:   dcl.VBox{Spacing: 6},
										Children: []dcl.Widget{
											dcl.Composite{
												Layout: dcl.HBox{Spacing: 6, Alignment: dcl.AlignHNearVNear},
												Children: []dcl.Widget{
													dcl.Label{
														Text:      "探测数据",
														Font:      dcl.Font{Bold: true},
														TextColor: walk.RGB(71, 85, 105),
													},
													dcl.HSpacer{},
													dcl.PushButton{
														Text:      "立即刷新",
														MinSize:   dcl.Size{Width: 80},
														OnClicked: func() { w.requestProbe(w.current) },
													},
												},
											},
											dcl.Composite{
												AssignTo: &w.probeContainer,
												MinSize:  dcl.Size{Height: 72},
												Layout:   dcl.Flow{Spacing: 6},
											},
											dcl.Label{
												AssignTo:  &w.lblProbeHint,
												Text:      "",
												TextColor: walk.RGB(148, 163, 184),
											},
											dcl.VSpacer{},
										},
									},
								},
							},
						},
					},
				},
			},
			// ---- 状态栏 ----
			// 只保留一行文字信息，勾选项移到菜单栏，避免底部占高。
			dcl.Composite{
				MaxSize: dcl.Size{Height: 24},
				MinSize: dcl.Size{Height: 24},
				Layout:  dcl.HBox{Spacing: 10, Margins: dcl.Margins{Left: 8, Top: 3, Right: 8, Bottom: 3}},
				Children: []dcl.Widget{
					dcl.Label{AssignTo: &w.lblStatusBar, Text: "共 0 个程序"},
					dcl.HSpacer{},
					dcl.Label{AssignTo: &w.lblAdmin, Text: adminText()},
				},
			},
		},
	}.Create()

	if err != nil {
		return err
	}

	w.mw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		w.onClosing(canceled)
	})
	w.mw.SizeChanged().Attach(func() {
		w.updateStatusBar()
		w.scheduleWindowStateSave()
	})
	w.mw.BoundsChanged().Attach(func() {
		w.scheduleWindowStateSave()
	})

	// 默认停留在「运行日志」页；状态页排在第二个。
	_ = w.tabs.SetCurrentIndex(0)

	w.buildTableContextMenu()
	w.buildTableDrag()
	return nil
}

// buildTableContextMenu 给程序列表挂上右键菜单。
//
// TableView 右键不会自动选中命中的行，这里先命中测试再手动选中，
// 避免菜单操作作用到上一次选中的程序上。
func (w *mainWindow) buildTableContextMenu() {
	if w.table == nil {
		return
	}
	menu, err := walk.NewMenu()
	if err != nil {
		return
	}

	add := walk.NewAction()
	_ = add.SetText("添加新程序…")
	add.Triggered().Attach(func() { w.addProgram() })
	_ = menu.Actions().Add(add)

	_ = menu.Actions().Add(walk.NewSeparatorAction())

	edit := walk.NewAction()
	_ = edit.SetText("编辑…")
	edit.Triggered().Attach(func() { w.editSelected() })
	_ = menu.Actions().Add(edit)

	remove := walk.NewAction()
	_ = remove.SetText("删除")
	remove.Triggered().Attach(func() { w.removeSelected() })
	_ = menu.Actions().Add(remove)

	_ = menu.Actions().Add(walk.NewSeparatorAction())

	start := walk.NewAction()
	_ = start.SetText("启动")
	start.Triggered().Attach(func() { w.startSelected() })
	_ = menu.Actions().Add(start)

	stop := walk.NewAction()
	_ = stop.SetText("停止")
	stop.Triggered().Attach(func() { w.stopSelected() })
	_ = menu.Actions().Add(stop)

	restart := walk.NewAction()
	_ = restart.SetText("重启")
	restart.Triggered().Attach(func() { w.restartSelected() })
	_ = menu.Actions().Add(restart)

	// 右键时按命中的行切换选中项；空白处右键则清空选择。
	w.table.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.RightButton {
			return
		}
		index := w.table.IndexAt(x, y)
		if index >= 0 {
			_ = w.table.SetCurrentIndex(index)
		}
		hasSelection := w.current != nil
		running := hasSelection && w.current.State() == StateRunning
		stopped := hasSelection && w.current.State() == StateStopped
		edit.SetEnabled(hasSelection)
		remove.SetEnabled(hasSelection)
		start.SetEnabled(stopped)
		stop.SetEnabled(running)
		restart.SetEnabled(hasSelection)
	})

	w.table.SetContextMenu(menu)
}

// updateStatusBar 汇总全局状态，显示在窗口底部。
func (w *mainWindow) updateStatusBar() {
	if w.lblStatusBar == nil {
		return
	}
	running, scheduled := 0, 0
	for _, r := range w.runners {
		if r.State() == StateRunning {
			running++
		}
		if r.ScheduleSummary() != "" {
			scheduled++
		}
	}
	text := fmt.Sprintf("共 %d 个程序，运行中 %d 个", len(w.runners), running)
	if scheduled > 0 {
		text += fmt.Sprintf("，已设置定时 %d 个", scheduled)
	}
	_ = w.lblStatusBar.SetText(text)
}

func adminText() string {
	if isAdministrator() {
		return "管理员权限：是"
	}
	return "管理员权限：否（需要时可整体提权）"
}

// ---------------------------------------------------------------- Runner

// makeRunner 创建一个带事件回调的 Runner。
func (w *mainWindow) makeRunner(cfg *ProgramConfig) *Runner {
	r := newRunner(cfg)
	r.OnStateChanged = func(runner *Runner) {
		w.uiAsync(func() { w.onRunnerState(runner) })
	}
	r.OnLog = func(runner *Runner, line string) {
		w.uiAsync(func() { w.onRunnerLog(runner, line) })
	}
	r.OnCrashed = func(runner *Runner, code int) {
		w.uiAsync(func() { w.onRunnerCrash(runner, code) })
	}
	r.OnExit = func(runner *Runner, info ExitInfo) {
		w.uiAsync(func() { w.onRunnerExit(runner, info) })
	}
	// 按天写日志文件。关闭时不创建目录，也不占文件句柄。
	r.SetLogFile(w.app.LogToFile, w.app.LogKeepDays)
	return r
}

// refreshLogWriters 在日志设置变化后重启所有 Runner 的文件写入。
func (w *mainWindow) refreshLogWriters() {
	for _, r := range w.runners {
		r.SetLogFile(w.app.LogToFile, w.app.LogKeepDays)
	}
}

// buildRunners 全量重建。只在启动时使用；编辑/新增/删除必须走增量方法，
// 否则会把所有正在运行的程序一起杀掉。
func (w *mainWindow) buildRunners() {
	for _, r := range w.runnersSnapshot() {
		r.Kill()
	}

	built := make([]*Runner, 0, len(w.app.Programs))
	for _, cfg := range w.app.Programs {
		built = append(built, w.makeRunner(cfg))
	}

	w.runnersMu.Lock()
	w.runners = built
	w.runnersMu.Unlock()

	w.model.rebuild(built)
	if len(built) > 0 {
		_ = w.table.SetCurrentIndex(0)
	}
}

// runnersSnapshot 返回当前 Runner 列表的副本，供非 UI 线程安全遍历。
func (w *mainWindow) runnersSnapshot() []*Runner {
	w.runnersMu.RLock()
	defer w.runnersMu.RUnlock()
	result := make([]*Runner, len(w.runners))
	copy(result, w.runners)
	return result
}

// runnerIndex 返回 Runner 在切片中的位置。
func (w *mainWindow) runnerIndex(r *Runner) int {
	w.runnersMu.RLock()
	defer w.runnersMu.RUnlock()
	for i, item := range w.runners {
		if item == r {
			return i
		}
	}
	return -1
}

// replaceRunner 只替换指定 Runner，其他程序完全不受影响。
func (w *mainWindow) replaceRunner(old *Runner, cfg *ProgramConfig) *Runner {
	index := w.runnerIndex(old)
	if index < 0 {
		return nil
	}
	old.Kill()
	// 日志文件句柄不关闭会一直占用文件，后续清理也会失败。
	old.CloseLogFile()
	replacement := w.makeRunner(cfg)
	w.runnersMu.Lock()
	w.runners[index] = replacement
	w.runnersMu.Unlock()
	w.model.replace(index, replacement)
	return replacement
}

// appendRunner 新增一个程序，已有程序保持原状。
func (w *mainWindow) appendRunner(cfg *ProgramConfig) *Runner {
	r := w.makeRunner(cfg)
	w.runnersMu.Lock()
	w.runners = append(w.runners, r)
	w.runnersMu.Unlock()
	w.model.insert(r)
	return r
}

// removeRunner 删除一个程序，其他程序保持原状。
func (w *mainWindow) removeRunner(target *Runner) {
	index := w.runnerIndex(target)
	if index < 0 {
		return
	}
	target.Kill()
	target.CloseLogFile()
	w.runnersMu.Lock()
	w.runners = append(w.runners[:index], w.runners[index+1:]...)
	w.runnersMu.Unlock()
	w.model.removeAt(index)
}

// uiAsync 把后台 goroutine 的回调切到 UI 线程。
func (w *mainWindow) uiAsync(fn func()) {
	if w.mw == nil || w.mw.IsDisposed() {
		return
	}
	defer func() { recover() }()
	w.mw.Synchronize(fn)
}

// performWebAction 执行 Web 端请求的动作。
//
// 直接操作 Runner（其方法本身线程安全），不依赖 UI 消息循环，
// 因此 Web 服务可以独立于界面工作。界面刷新通过 uiAsync
// 异步通知——HTTP 响应不需要等待重绘完成。
func (w *mainWindow) performWebAction(action, id string) (string, bool) {
	switch action {
	case "startAll":
		for _, runner := range w.runnersSnapshot() {
			w.startRunnerDirect(runner)
		}
		w.refreshUIAsync()
		return "已启动全部程序", true
	case "stopAll":
		for _, runner := range w.runnersSnapshot() {
			if runner.State() != StateStopped {
				go runner.Stop()
			}
		}
		w.refreshUIAsync()
		return "已停止全部程序", true
	}

	var runner *Runner
	for _, candidate := range w.runnersSnapshot() {
		if candidate.Config().ID == id {
			runner = candidate
			break
		}
	}
	if runner == nil {
		return "程序不存在", false
	}

	switch action {
	case "start":
		if runner.IsRunning() {
			return "程序已在运行", true
		}
		if err := w.startRunnerDirect(runner); err != nil {
			return "启动失败：" + err.Error(), false
		}
		return "已启动 " + runner.Config().Name, true
	case "stop":
		if !runner.IsRunning() {
			return "程序未运行", true
		}
		go runner.Stop()
		return "正在停止 " + runner.Config().Name, true
	case "restart":
		go func() {
			if runner.State() != StateStopped {
				runner.Stop()
			}
			runner.MarkHangRestarted()
			if err := runner.Start(AppDir(), false); err != nil {
				runner.appendLog("=== 重启失败：" + err.Error())
			}
			w.refreshUIAsync()
		}()
		return "正在重启 " + runner.Config().Name, true
	}
	return "未知操作：" + action, false
}

// startRunnerDirect 启动程序并返回错误，供 Web 端使用。
func (w *mainWindow) startRunnerDirect(runner *Runner) error {
	if runner.IsRunning() {
		return nil
	}
	err := runner.Start(AppDir(), false)
	w.refreshUIAsync()
	return err
}

// refreshUIAsync 请求界面刷新。窗口已关闭时静默忽略。
func (w *mainWindow) refreshUIAsync() {
	w.uiAsync(func() {
		w.model.publishAll()
		w.updateStatusBar()
		if w.current != nil {
			w.refreshDetail()
		}
	})
}

func (w *mainWindow) onRunnerState(r *Runner) {
	w.model.publishAll()
	if r == w.current {
		w.refreshDetail()
	}
	w.updateTrayTooltip()
}

func (w *mainWindow) onRunnerLog(r *Runner, line string) {
	if r != w.current || w.logEdit == nil {
		return
	}
	w.appendLogLine(line)
}

// appendLogLine 追加一行日志。Windows 的 EDIT 控件只识别 \r\n 换行，
// 单独用 \n 会把整段日志挤成一行。
func (w *mainWindow) appendLogLine(line string) {
	if w.logEdit == nil {
		return
	}
	// 只有用户本来就在底部时才跟随滚动；
	// 向上翻看历史日志时不要把它拽回去。
	firstVisible := w.logEdit.SendMessage(win.EM_GETFIRSTVISIBLELINE, 0, 0)
	lineCount := w.logEdit.SendMessage(win.EM_GETLINECOUNT, 0, 0)
	visibleLines := 0
	if bounds := w.logEdit.BoundsPixels(); bounds.Height > 0 {
		visibleLines = int(bounds.Height) / 18
	}
	atBottom := visibleLines > 0 &&
		int(lineCount)-int(firstVisible) <= visibleLines+1

	w.logEdit.AppendText(time.Now().Format("15:04:05") + "  " + line + "\r\n")

	// 控件里的文本会随运行时间无限增长，长跑之后滚动和重绘都会变慢。
	// 超过上限时删掉前 1/4，保留最近的内容。
	if length := w.logEdit.TextLength(); length > maxLogUICchars {
		keep := length - maxLogUICchars/2
		w.logEdit.SetTextSelection(0, keep)
		w.logEdit.ReplaceSelectedText("", false)
	}

	if atBottom {
		w.logEdit.SendMessage(win.EM_SETSEL, 0x7FFFFFFF, 0x7FFFFFFF)
		w.logEdit.SendMessage(win.EM_SCROLLCARET, 0, 0)
	}
}

// onRunnerCrash 处理异常退出：写日志并按配置播放提示音 / 弹气泡。
//
// 单个程序崩溃本身由 Runner 的重启逻辑处理；这里只负责提醒用户。
func (w *mainWindow) onRunnerCrash(r *Runner, code int) {
	if r == w.current {
		w.appendLogLine(fmt.Sprintf("=== 检测到异常退出（退出码 %d），已安排重启", code))
	}
	w.notifyCrash(r, code)
}

// notifyCrash 按配置发出崩溃提醒。
// 同一程序在冷却期内只提醒一次，避免反复崩溃时疯狂弹窗和响铃。
func (w *mainWindow) notifyCrash(r *Runner, code int) {
	cfg := r.Config()
	if !w.app.CrashNotify {
		return
	}
	// 冷却检查：按程序 ID 分别计时。
	now := time.Now()
	if last, ok := w.crashNotifiedAt[cfg.ID]; ok && now.Sub(last) < w.app.crashCooldown() {
		return
	}
	if w.crashNotifiedAt == nil {
		w.crashNotifiedAt = map[string]time.Time{}
	}
	w.crashNotifiedAt[cfg.ID] = now

	if w.app.CrashSound {
		beepWarning()
	}
	if w.app.CrashBalloon && w.tray != nil {
		// 窗口在前台时也提示：用户可能正看着界面，却不知道后台程序挂了。
		title := "程序异常退出：" + cfg.Name
		message := fmt.Sprintf("退出码 %d，已安排自动重启。", code)
		_ = w.tray.ShowWarning(title, message)
	}
}

// ---------------------------------------------------------------- 选择与详情

func (w *mainWindow) onTableSelection() {
	if w.reordering || w.drag.dragging {
		return
	}
	r := w.model.runnerAt(w.table.CurrentIndex())
	if r == nil {
		w.current = nil
		w.showEmptyDetail()
		return
	}
	if r == w.current {
		return
	}
	w.current = r
	w.refreshDetailFull()
}

func (w *mainWindow) showEmptyDetail() {
	_ = w.lblTitle.SetText("未选择程序")
	_ = w.lblState.SetText("")
	_ = w.lblInfo.SetText("点击「添加」创建第一个被管理的程序")
	_ = w.lblMeta.SetText("")
	w.clearProbeFields()
	if w.lblProbeHint != nil {
		_ = w.lblProbeHint.SetText("")
	}
	if w.logEdit != nil {
		_ = w.logEdit.SetText("")
	}
	w.setButtonsEnabled(false, false, false)
}

func (w *mainWindow) refreshDetailFull() {
	if w.current == nil {
		w.showEmptyDetail()
		return
	}
	cfg := w.current.Config()
	_ = w.lblTitle.SetText(cfg.Name)
	_ = w.lblMeta.SetText(w.describeProgram(cfg))
	// 切换程序时按 CRLF 重新加载整段日志，避免显示成一行。
	_ = w.logEdit.SetText(w.current.DumpLog())
	w.refreshDetail()
	w.requestProbe(w.current)
	w.updateStatusBar()
}

// describeProgram 汇总右栏的固定信息：路径、类型、定时、探测。
// describeProgram 生成日志页顶部的一行摘要。完整路径已由悬停提示给出，
// 这里只放最需要快速确认的信息，避免占满一行。
func (w *mainWindow) describeProgram(cfg *ProgramConfig) string {
	parts := make([]string, 0, 4)
	label := cfg.ScriptLabel()
	if cfg.NeedsInterpreter() {
		label += "（解释器）"
	}
	parts = append(parts, label)
	if summary := w.current.ScheduleSummary(); summary != "" {
		parts = append(parts, "定时 "+summary)
	}
	if cfg.ProbeEnabled {
		parts = append(parts, fmt.Sprintf("探测 %d 秒", cfg.ProbeInterval/1000))
	}
	if cfg.AutoRestart {
		parts = append(parts, "崩溃重启")
	}
	return strings.Join(parts, " · ")
}

func (w *mainWindow) refreshDetail() {
	if w.current == nil {
		w.setButtonsEnabled(false, false, false)
		return
	}
	state := w.current.State()
	_ = w.lblState.SetText("● " + state.String())
	switch state {
	case StateRunning:
		info := fmt.Sprintf("PID %d 　运行时长 %s", w.current.PID(), formatUptime(w.current.Uptime()))
		if w.current.Config().RunAsAdmin {
			info += " 　（管理员）"
		}
		_ = w.lblInfo.SetText(info)
	case StateStopped:
		_ = w.lblInfo.SetText("当前未运行")
	default:
		_ = w.lblInfo.SetText("…")
	}
	w.setButtonsEnabled(state == StateStopped, state == StateRunning, true)
}

// ---------------------------------------------------------------- 批量与日志操作

func (w *mainWindow) startAll() {
	for _, r := range w.runners {
		w.tryStart(r, true)
	}
}

func (w *mainWindow) stopAll() {
	for _, r := range w.runners {
		if r.State() == StateStopped {
			continue
		}
		go r.Stop()
	}
}

func (w *mainWindow) clearCurrentLog() {
	if w.current == nil {
		return
	}
	w.current.ClearLog()
	if w.logEdit != nil {
		_ = w.logEdit.SetText("")
	}
}

func (w *mainWindow) copyCurrentLog() {
	if w.current == nil || w.logEdit == nil {
		return
	}
	if err := walk.Clipboard().SetText(w.logEdit.Text()); err != nil {
		walk.MsgBox(w.mw, "复制失败", err.Error(), walk.MsgBoxIconWarning)
	}
}

// setButtonsEnabled 现在改为刷新菜单项可用性；保留函数名以减少调用点改动。
func (w *mainWindow) setButtonsEnabled(canStart, canStop, hasSelection bool) {
	w.updateMenuEnabled()
	if w.btnClearLog != nil {
		w.btnClearLog.SetEnabled(hasSelection)
	}
}

func formatUptime(d time.Duration) string {
	if d <= 0 {
		return "-"
	}
	if d >= 24*time.Hour {
		days := int(d / (24 * time.Hour))
		return fmt.Sprintf("%d天 %02d:%02d", days, int(d.Hours())%24, int(d.Minutes())%60)
	}
	if d >= time.Hour {
		return fmt.Sprintf("%02d:%02d:%02d", int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60)
	}
	return fmt.Sprintf("%02d:%02d", int(d.Minutes()), int(d.Seconds())%60)
}

// ---------------------------------------------------------------- 探测展示

func (w *mainWindow) clearProbeFields() {
	if w.probeContainer == nil {
		return
	}
	w.probeContainer.SetSuspended(true)
	children := w.probeContainer.Children()
	for children.Len() > 0 {
		children.At(0).Dispose()
	}
	w.probeContainer.SetSuspended(false)
	w.setStatusTabTitle(0)
}

func (w *mainWindow) renderProbe(result *ProbeResult) {
	w.clearProbeFields()
	if w.probeContainer == nil || result == nil {
		return
	}
	container := w.probeContainer
	container.SetSuspended(true)
	defer container.SetSuspended(false)

	for i, field := range result.Fields {
		if i >= 40 {
			break
		}
		text := field.Value
		if field.Key != "" {
			text = field.Key + "：" + field.Value
		}
		label, err := walk.NewLabel(container)
		if err != nil {
			continue
		}
		_ = label.SetText(text)
		_ = label.SetMinMaxSize(walk.Size{Width: 210, Height: 0}, walk.Size{Width: 210, Height: 0})
		if result.Level == ProbeBad {
			label.SetTextColor(walk.RGB(220, 38, 38))
		}
	}
	w.updateProbeHint(result)
}

// updateProbeHint 在状态页底部说明当前探测情况，避免空白页让人困惑。
func (w *mainWindow) updateProbeHint(result *ProbeResult) {
	if w.lblProbeHint == nil {
		return
	}
	if w.current == nil {
		_ = w.lblProbeHint.SetText("")
		return
	}
	cfg := w.current.Config()
	switch {
	case !cfg.ProbeEnabled:
		_ = w.lblProbeHint.SetText("该程序未启用状态探测。" +
			"可在「编辑 → 状态探测」中配置查询命令，这里会显示解析结果。")
	case !w.current.IsRunning():
		_ = w.lblProbeHint.SetText("程序未运行，暂无探测数据。")
	case result == nil || len(result.Fields) == 0:
		_ = w.lblProbeHint.SetText("等待探测结果…（查询命令：" +
			cfg.ProbeCommand + "）")
	default:
		level := "未知"
		switch result.Level {
		case ProbeOK:
			level = "正常"
		case ProbeBad:
			level = "异常"
		}
		_ = w.lblProbeHint.SetText(fmt.Sprintf("状态：%s　已解析 %d 项　每 %d 秒刷新",
			level, len(result.Fields), cfg.ProbeInterval/1000))
	}
	w.setStatusTabTitle(probeFieldCount(result))
}

// probeFieldCount 返回状态页应展示的数据量，用于标题提示。
func probeFieldCount(result *ProbeResult) int {
	if result == nil {
		return 0
	}
	return len(result.Fields)
}

// setStatusTabTitle 在状态页标题上附带数据量，不切页也能看出有没有内容。
func (w *mainWindow) setStatusTabTitle(count int) {
	if w.statusPage == nil {
		return
	}
	title := "运行状态"
	if count > 0 {
		title = fmt.Sprintf("运行状态 (%d)", count)
	}
	_ = w.statusPage.SetTitle(title)
}

// ---------------------------------------------------------------- 动作

func (w *mainWindow) startSelected() {
	if w.current == nil {
		return
	}
	w.tryStart(w.current, false)
}

func (w *mainWindow) tryStart(r *Runner, silent bool) {
	if r.IsRunning() {
		return
	}
	if err := r.Start(AppDir(), false); err != nil {
		if !silent {
			walk.MsgBox(w.mw, "启动失败", err.Error(), walk.MsgBoxIconError)
		}
	}
	w.model.publishAll()
	if r == w.current {
		w.refreshDetail()
	}
}

func (w *mainWindow) stopSelected() {
	if w.current == nil || w.current.State() == StateStopped {
		return
	}
	r := w.current
	go r.Stop() // 停止可能等待超时，放到后台避免卡界面
}

func (w *mainWindow) restartSelected() {
	if w.current == nil {
		return
	}
	r := w.current
	go func() {
		if r.State() != StateStopped {
			r.Stop()
		}
		if err := r.Start(AppDir(), false); err != nil {
			msg := err.Error()
			w.uiAsync(func() {
				walk.MsgBox(w.mw, "重启失败", msg, walk.MsgBoxIconError)
			})
		}
	}()
}

func (w *mainWindow) addProgram() {
	template := newProgramConfig()
	cfg, ok := showProgramDialog(w.mw, template)
	if !ok {
		return
	}
	cfg.ID = newID()
	w.app.Programs = append(w.app.Programs, cfg)
	w.saveConfig()
	clearIconCache()
	// 只追加新行，不影响其他正在运行的程序。
	w.appendRunner(cfg)
	w.selectByID(cfg.ID)
}

func (w *mainWindow) editSelected() {
	if w.current == nil {
		return
	}
	old := w.current.Config()
	cfg, ok := showProgramDialog(w.mw, old)
	if !ok {
		return
	}
	cfg.ID = old.ID
	for i, p := range w.app.Programs {
		if p.ID == old.ID {
			w.app.Programs[i] = cfg
			break
		}
	}
	w.saveConfig()
	clearIconCache()

	// 只替换被编辑的这一个 Runner，其他程序保持运行。
	// 这里的程序若本来在运行，重启后才会应用新参数。
	previous := w.current
	wasRunning := previous.IsRunning()
	replacement := w.replaceRunner(previous, cfg)
	if replacement == nil {
		return
	}
	// 索引没变时 SetCurrentIndex 不会触发选中事件，
	// 必须显式把 current 指向新 Runner 并刷新详情。
	w.current = replacement
	w.selectByID(cfg.ID)
	w.current = replacement
	w.refreshDetailFull()
	if wasRunning {
		walk.MsgBox(w.mw, "提示",
			"该程序正在运行，已被停止；新配置将在下次启动时生效。\n其他程序未受影响。",
			walk.MsgBoxIconInformation)
	}
}

func (w *mainWindow) removeSelected() {
	if w.current == nil {
		return
	}
	cfg := w.current.Config()
	if walk.MsgBox(w.mw, "删除程序", "确定删除 "+cfg.Name+" 吗？",
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
		return
	}
	for i, p := range w.app.Programs {
		if p.ID == cfg.ID {
			w.app.Programs = append(w.app.Programs[:i], w.app.Programs[i+1:]...)
			break
		}
	}
	w.saveConfig()
	clearIconCache()

	// 只移除这一行，其他程序继续运行。
	target := w.current
	w.current = nil
	w.removeRunner(target)
	if len(w.runners) == 0 {
		w.showEmptyDetail()
	} else {
		_ = w.table.SetCurrentIndex(0)
	}
}

func (w *mainWindow) selectByID(id string) {
	for i, r := range w.runners {
		if r.Config().ID == id {
			_ = w.table.SetCurrentIndex(i)
			return
		}
	}
}

// moveProgram 把第 from 个程序移到最终位置 to，同步更新列表模型、
// runners 切片与配置文件。拖动排序结束后调用。
//
// 只调整顺序，不重启任何进程；当前选中的程序跟着原行一起移动，
// 详情区内容不变。
func (w *mainWindow) moveProgram(from, to int) bool {
	if from == to {
		return false
	}
	count := w.model.RowCount()
	if from < 0 || from >= count || to < 0 || to >= count {
		return false
	}
	moved := w.model.runnerAt(from)
	if moved == nil {
		return false
	}
	// 选中行不是被拖动的行时，重排后它的新位置要单独算。
	selected := w.current
	newSelected := w.model.indexOf(selected)
	if selected != nil && selected != moved && newSelected >= 0 {
		newSelected = shiftIndexForMove(newSelected, from, to)
	} else {
		newSelected = to
	}

	// 重排期间屏蔽选中事件：walk 在删除行时会把当前索引临时设成 -1，
	// 不屏蔽的话详情区会闪一下「未选择程序」。
	w.reordering = true
	ok := w.model.move(from, to)
	w.reordering = false
	if !ok {
		return false
	}

	w.runnersMu.Lock()
	w.runners = moveSlice(w.runners, from, to)
	w.runnersMu.Unlock()

	if w.app != nil {
		if cfgIdx := w.configIndexByID(moved.Config().ID); cfgIdx >= 0 && to < len(w.app.Programs) {
			w.app.Programs = moveSlice(w.app.Programs, cfgIdx, to)
		}
		w.saveConfig()
	}

	// 详情区不再重新载入：若选中行不是被拖动的行，内容同样没变。
	w.current = selected
	if w.table != nil {
		if selected != nil {
			_ = w.table.SetCurrentIndex(newSelected)
		}
		_ = w.table.Invalidate()
	}
	return true
}

// shiftIndexForMove 计算「把第 from 行移到最终位置 to」后，
// 原本位于 index 的其它行的新下标。
func shiftIndexForMove(index, from, to int) int {
	if index == from {
		return to
	}
	switch {
	case from < to && index > from && index <= to:
		return index - 1
	case from > to && index >= to && index < from:
		return index + 1
	}
	return index
}

// configIndexByID 返回配置里指定 ID 的下标，找不到时返回 -1。
func (w *mainWindow) configIndexByID(id string) int {
	for i, p := range w.app.Programs {
		if p != nil && p.ID == id {
			return i
		}
	}
	return -1
}

func (w *mainWindow) saveConfig() {
	if err := w.app.save(); err != nil {
		walk.MsgBox(w.mw, "保存失败", err.Error(), walk.MsgBoxIconError)
	}
}

// ---------------------------------------------------------------- 菜单栏

// buildMenuItems 构建窗口菜单栏。原来工具栏上的所有操作都收进这里，
// 顶部因此不再占用任何高度。
func (w *mainWindow) buildMenuItems() []dcl.MenuItem {
	// 选中程序相关动作：没有选中时应禁用。
	selectionItems := []dcl.MenuItem{
		dcl.Action{
			AssignTo:    &w.actionEdit,
			Text:        "编辑…",
			OnTriggered: func() { w.editSelected() },
		},
		dcl.Action{
			AssignTo:    &w.actionRemove,
			Text:        "删除",
			OnTriggered: func() { w.removeSelected() },
		},
		dcl.Separator{},
		dcl.Action{
			AssignTo:    &w.actionStart,
			Text:        "启动",
			OnTriggered: func() { w.startSelected() },
		},
		dcl.Action{
			AssignTo:    &w.actionStop,
			Text:        "停止",
			OnTriggered: func() { w.stopSelected() },
		},
		dcl.Action{
			AssignTo:    &w.actionRestart,
			Text:        "重启",
			OnTriggered: func() { w.restartSelected() },
		},
	}

	return []dcl.MenuItem{
		dcl.Menu{
			Text: "程序(&P)",
			Items: append([]dcl.MenuItem{
				dcl.Action{
					AssignTo:    &w.actionAdd,
					Text:        "添加新程序…",
					Shortcut:    dcl.Shortcut{Modifiers: walk.ModControl, Key: walk.KeyN},
					OnTriggered: func() { w.addProgram() },
				},
				dcl.Separator{},
			}, selectionItems...),
		},
		dcl.Menu{
			Text: "批量(&B)",
			Items: []dcl.MenuItem{
				dcl.Action{Text: "启动全部", OnTriggered: func() { w.startAll() }},
				dcl.Action{Text: "停止全部", OnTriggered: func() { w.stopAll() }},
			},
		},
		dcl.Menu{
			Text: "选项(&O)",
			Items: []dcl.MenuItem{
				dcl.Action{
					AssignTo:  &w.actionAutoStart,
					Text:      "开机自动启动本管理器",
					Checkable: true,
					Checked:   w.app.AutoStartManager,
					OnTriggered: func() {
						w.toggleAutoStart(w.actionAutoStart.Checked())
					},
				},
				dcl.Action{
					AssignTo:  &w.actionMinimize,
					Text:      "关闭窗口时最小化到托盘",
					Checkable: true,
					Checked:   w.app.MinimizeToTray,
					OnTriggered: func() {
						w.toggleMinimize(w.actionMinimize.Checked())
					},
				},
				dcl.Separator{},
				dcl.Menu{
					Text:  "崩溃提醒",
					Items: w.buildCrashNotifyItems(),
				},
				dcl.Menu{
					Text:  "日志文件",
					Items: w.buildLogFileItems(),
				},
				dcl.Separator{},
				dcl.Action{
					Text:        "通知设置…",
					OnTriggered: func() { w.openNotifySettings() },
				},
				dcl.Separator{},
				dcl.Action{
					AssignTo:  &w.actionWeb,
					Text:      "启用 Web 管理",
					Checkable: true,
					Checked:   w.app.WebEnabled,
					OnTriggered: func() {
						w.toggleWeb(w.actionWeb.Checked())
					},
				},
				dcl.Action{
					AssignTo:    &w.actionWebSettings,
					Text:        "Web 管理设置…",
					OnTriggered: func() { w.openWebSettings() },
				},
				dcl.Separator{},
				dcl.Action{
					Text:        "打开配置目录",
					OnTriggered: func() { openConfigFolder() },
				},
			},
		},
		dcl.Action{
			Text:        "关于",
			OnTriggered: func() { w.showAbout() },
		},
	}
}

// showAbout 显示版本与基本信息。
func (w *mainWindow) showAbout() {
	walk.MsgBox(w.mw, "关于 MultiPro",
		"MultiPro 通用程序管理器\n\n"+
			"管理多个长驻程序的启动、停止与定时执行。\n"+
			"配置文件："+stateConfigPath()+"\n\n"+
			adminText(),
		walk.MsgBoxIconInformation)
}

// stateConfigPath 返回配置文件路径，取不到时给出占位说明。
func stateConfigPath() string {
	path, err := configPath()
	if err != nil {
		return "(不可用)"
	}
	return path
}

// updateMenuEnabled 根据当前选择与运行状态刷新菜单项的可用性。
func (w *mainWindow) updateMenuEnabled() {
	hasSelection := w.current != nil
	running := hasSelection && w.current.State() == StateRunning
	stopped := hasSelection && w.current.State() == StateStopped

	if w.actionEdit != nil {
		w.actionEdit.SetEnabled(hasSelection)
	}
	if w.actionRemove != nil {
		w.actionRemove.SetEnabled(hasSelection)
	}
	if w.actionStart != nil {
		w.actionStart.SetEnabled(stopped)
	}
	if w.actionStop != nil {
		w.actionStop.SetEnabled(running)
	}
	if w.actionRestart != nil {
		w.actionRestart.SetEnabled(hasSelection)
	}
}

// ---------------------------------------------------------------- 托盘

func (w *mainWindow) buildTray() {
	tray, err := walk.NewNotifyIcon(w.mw)
	if err != nil {
		return
	}
	w.tray = tray

	_ = tray.SetIcon(trayIconImage())
	_ = tray.SetToolTip("MultiPro 程序管理器")
	_ = tray.SetVisible(true)

	tray.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
		if button == walk.LeftButton {
			w.restoreFromTray()
		}
	})

	show := walk.NewAction()
	_ = show.SetText("显示主窗口")
	show.Triggered().Attach(func() { w.restoreFromTray() })
	w.trayShow = show

	startAll := walk.NewAction()
	_ = startAll.SetText("启动全部")
	startAll.Triggered().Attach(func() {
		for _, r := range w.runners {
			w.tryStart(r, true)
		}
	})
	w.trayStart = startAll

	stopAll := walk.NewAction()
	_ = stopAll.SetText("停止全部")
	stopAll.Triggered().Attach(func() {
		for _, r := range w.runners {
			go r.Stop()
		}
	})
	w.trayStop = stopAll

	sep1 := walk.NewSeparatorAction()
	sep2 := walk.NewSeparatorAction()

	exit := walk.NewAction()
	_ = exit.SetText("退出")
	exit.Triggered().Attach(func() { w.exitApplication() })
	w.trayExit = exit

	actions := tray.ContextMenu().Actions()
	_ = actions.Add(show)
	_ = actions.Add(sep1)
	_ = actions.Add(startAll)
	_ = actions.Add(stopAll)
	_ = actions.Add(sep2)
	_ = actions.Add(exit)

	w.updateTrayTooltip()
}

func (w *mainWindow) restoreFromTray() {
	w.mw.Show()
	w.mw.SetFocus()
}

func (w *mainWindow) updateTrayTooltip() {
	if w.tray == nil {
		return
	}
	running := 0
	for _, r := range w.runners {
		if r.State() == StateRunning {
			running++
		}
	}
	text := "MultiPro 程序管理器 - 无运行程序"
	if running > 0 {
		text = fmt.Sprintf("MultiPro | 运行中 %d/%d", running, len(w.runners))
	}
	_ = w.tray.SetToolTip(text)
}

func (w *mainWindow) exitApplication() {
	w.exiting = true
	running := 0
	for _, r := range w.runners {
		if r.IsRunning() {
			running++
		}
	}
	if running > 0 {
		if walk.MsgBox(w.mw, "退出", fmt.Sprintf("仍有 %d 个程序在运行，退出将全部停止。确定退出吗？", running),
			walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
			w.exiting = false
			return
		}
	}
	// 退出前记录窗口位置，下次启动时恢复。
	saveWindowState(w.mw)
	if w.web != nil {
		w.web.Stop()
	}

	for _, r := range w.runners {
		r.Kill()
		r.CloseLogFile()
	}
	if w.tray != nil {
		_ = w.tray.SetVisible(false)
		w.tray.Dispose()
		w.tray = nil
	}
	w.mw.Dispose()
}

func (w *mainWindow) onClosing(canceled *bool) {
	if w.exiting {
		return
	}
	if w.app.MinimizeToTray {
		*canceled = true
		w.mw.Hide()
		if !w.trayHintShown && w.app.ShowTrayHint && w.tray != nil {
			w.trayHintShown = true
			_ = w.tray.ShowInfo("MultiPro 仍在运行",
				"程序已最小化到托盘。右键托盘图标可退出。")
		}
		return
	}
	// 未启用托盘常驻：按退出处理。
	running := 0
	for _, r := range w.runners {
		if r.IsRunning() {
			running++
		}
	}
	if running > 0 {
		if walk.MsgBox(w.mw, "退出", "仍有程序在运行，退出将全部停止。确定退出吗？",
			walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
			*canceled = true
			return
		}
	}
	w.exiting = true
	saveWindowState(w.mw)
	for _, r := range w.runners {
		r.Kill()
		r.CloseLogFile()
	}
}

// ---------------------------------------------------------------- 定时器

func (w *mainWindow) startTimers() {
	// 每秒刷新：运行状态列、PID、运行时长、探测与定时调度。
	uiTimer := time.NewTicker(time.Second)
	go func() {
		for range uiTimer.C {
			if w.mw.IsDisposed() {
				return
			}
			w.uiAsync(func() {
				w.model.publishAll()
				if w.current != nil {
					w.refreshDetail()
				}
				w.runSchedules()
				w.runHangDetection()
				w.runProbes()
				w.updateStatusBar()
			})
		}
	}()
}

// runSchedules 检查每个程序的定时启动/停止与周期重启。
// 触发动作放在后台执行，避免停止操作阻塞界面。
func (w *mainWindow) runSchedules() {
	now := time.Now()
	for _, r := range w.runners {
		switch r.CheckSchedule(now) {
		case ActionStart:
			w.appendSchedLog(r, "到达定时启动时间")
			w.pushNotify(r, EventScheduled, "按定时计划启动")
			w.tryStart(r, true)
		case ActionStop:
			w.appendSchedLog(r, "到达定时停止时间")
			w.pushNotify(r, EventScheduled, "按定时计划停止")
			go r.Stop()
		case ActionRestart:
			w.appendSchedLog(r, "到达周期重启时间")
			w.pushNotify(r, EventScheduled,
				fmt.Sprintf("按计划重启（每 %d 分钟）", r.Config().RestartEveryMin))
			go func(runner *Runner) {
				runner.Stop()
				runner.MarkHangRestarted()
				if err := runner.Start(AppDir(), false); err != nil {
					w.uiAsync(func() {
						w.appendSchedLog(runner, "周期重启失败："+err.Error())
					})
				}
			}(r)
		}
	}
}

// runHangDetection 检查进程是否长时间没有输出。
//
// 进程还活着但不再产生任何日志，通常意味着死锁、卡在 IO 或
// 内部循环空转。判定后发通知，并按配置重启。
func (w *mainWindow) runHangDetection() {
	now := time.Now()
	for _, r := range w.runners {
		enabled, timeout := w.hangSettingsFor(r.Config())
		if !enabled {
			continue
		}
		if !r.CheckHang(timeout, now) {
			continue
		}

		minutes := int(timeout.Minutes())
		message := fmt.Sprintf("已 %d 分钟没有日志输出，判定为无响应", minutes)
		r.appendLog("=== " + message)
		w.pushNotify(r, EventHung, message)

		if w.app.HangAutoRestart {
			r.appendLog("=== 正在重启无响应的程序")
			go func(runner *Runner) {
				runner.Stop()
				runner.MarkHangRestarted()
				if err := runner.Start(AppDir(), false); err != nil {
					w.uiAsync(func() {
						runner.appendLog("=== 卡死重启失败：" + err.Error())
					})
				}
			}(r)
		}
	}
}

// hangSettingsFor 解析某个程序实际生效的卡死检测设置。
//
// 优先级：程序显式配置 > 全局默认。完全不输出日志的程序
// （纯 GUI 常驻、按事件触发的守护进程）需要在程序里设成 off，
// 否则会被误判并反复重启。
func (w *mainWindow) hangSettingsFor(cfg *ProgramConfig) (enabled bool, timeout time.Duration) {
	timeoutMin := w.app.HangTimeoutMin
	if cfg.HangTimeoutMin > 0 {
		timeoutMin = cfg.HangTimeoutMin
	}

	switch strings.ToLower(strings.TrimSpace(cfg.HangMode)) {
	case "on":
		enabled = true
	case "off":
		enabled = false
	default:
		enabled = w.app.HangDetect
	}

	if timeoutMin <= 0 {
		timeoutMin = 10
	}
	return enabled, time.Duration(timeoutMin) * time.Minute
}

// appendSchedLog 把调度动作写进当前程序的日志页。
func (w *mainWindow) appendSchedLog(r *Runner, message string) {
	r.appendLog("=== " + message)
}

// runProbes 检查到期的探测，在后台执行，结果回到 UI 线程渲染。
func (w *mainWindow) runProbes() {
	for _, r := range w.runners {
		if !r.ProbeDue() {
			continue
		}
		r.MarkProbed()
		go func(runner *Runner) {
			result := runner.Probe(AppDir())
			if result == nil {
				return
			}
			w.uiAsync(func() {
				if runner == w.current {
					w.renderProbe(result)
				}
			})
		}(r)
	}
}

func (w *mainWindow) requestProbe(r *Runner) {
	if r == nil || !r.Config().ProbeEnabled || !r.IsRunning() {
		w.clearProbeFields()
		w.updateProbeHint(nil)
		return
	}
	r.MarkProbed()
	go func(runner *Runner) {
		result := runner.Probe(AppDir())
		if result == nil {
			return
		}
		w.uiAsync(func() {
			if runner == w.current {
				w.renderProbe(result)
			}
		})
	}(r)
}

// ---------------------------------------------------------------- 自启

func (w *mainWindow) applyAutoStartFromConfig() {
	_ = applyAutoStart(w.app.AutoStartManager)
	w.syncMenuChecks()
	w.syncCrashMenu()
	w.syncLogMenu()
	w.syncWebMenu()
}

// toggleAutoStart 由菜单项触发。菜单是勾选式的，状态即当前值。
func (w *mainWindow) toggleAutoStart(enabled bool) {
	w.app.AutoStartManager = enabled
	if err := applyAutoStart(enabled); err != nil {
		walk.MsgBox(w.mw, "开机自启", err.Error(), walk.MsgBoxIconWarning)
		// 写入注册表失败时把菜单勾选恢复成实际状态。
		w.syncMenuChecks()
	}
	w.saveConfig()
}

func (w *mainWindow) toggleMinimize(enabled bool) {
	w.app.MinimizeToTray = enabled
	w.saveConfig()
	w.syncMenuChecks()
}

// syncMenuChecks 让菜单里的勾选状态与配置保持一致。
func (w *mainWindow) syncMenuChecks() {
	if w.actionAutoStart != nil {
		_ = w.actionAutoStart.SetChecked(w.app.AutoStartManager)
	}
	if w.actionMinimize != nil {
		_ = w.actionMinimize.SetChecked(w.app.MinimizeToTray)
	}
}

func (w *mainWindow) startAutoPrograms() {
	for _, r := range w.runners {
		if r.Config().AutoStart {
			w.tryStart(r, true)
		}
	}
}

// ---------------------------------------------------------------- 工具

func execCommand(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	return cmd.Start()
}

// splitArgs 把用户写的命令行拆成参数列表。
// 对 Windows 程序来说 Go 会重新拼回原始命令行，因此这里只需简单按空白拆分。
func splitArgs(line string) []string {
	return strings.Fields(line)
}

// scheduleWindowStateSave 在窗口位置变化后延迟保存。
//
// 拖动窗口会连续触发大量事件，直接写盘过于频繁；因此合并成
// 一次延迟写入。这样即使程序被强制结束（任务管理器、断电），
// 也能保留最近一次的位置。
func (w *mainWindow) scheduleWindowStateSave() {
	if w.windowSaveTimer != nil {
		w.windowSaveTimer.Stop()
	}
	w.windowSaveTimer = time.AfterFunc(800*time.Millisecond, func() {
		w.uiAsync(func() { saveWindowState(w.mw) })
	})
}

// buildCrashNotifyItems 构建「崩溃提醒」子菜单。
//
// 默认开启：程序挂了没人知道是最常见的运维问题。
// 高频重启的程序容易刷屏，所以提供总开关与独立的声音/气泡选项。
func (w *mainWindow) buildCrashNotifyItems() []dcl.MenuItem {
	return []dcl.MenuItem{
		dcl.Action{
			AssignTo:  &w.actionCrashNotify,
			Text:      "启用崩溃提醒",
			Checkable: true,
			Checked:   w.app.CrashNotify,
			OnTriggered: func() {
				w.setCrashNotify(w.actionCrashNotify.Checked())
			},
		},
		dcl.Separator{},
		dcl.Action{
			AssignTo:  &w.actionCrashSound,
			Text:      "播放提示音",
			Checkable: true,
			Checked:   w.app.CrashSound,
			OnTriggered: func() {
				w.app.CrashSound = w.actionCrashSound.Checked()
				w.saveConfig()
				w.syncCrashMenu()
			},
		},
		dcl.Action{
			AssignTo:  &w.actionCrashBalloon,
			Text:      "弹出托盘气泡",
			Checkable: true,
			Checked:   w.app.CrashBalloon,
			OnTriggered: func() {
				w.app.CrashBalloon = w.actionCrashBalloon.Checked()
				w.saveConfig()
				w.syncCrashMenu()
			},
		},
		dcl.Separator{},
		dcl.Action{
			Text:        "测试提醒效果",
			OnTriggered: func() { w.testCrashNotify() },
		},
	}
}

// setCrashNotify 开关崩溃提醒。关闭时会同时禁用子项，避免误操作。
func (w *mainWindow) setCrashNotify(enabled bool) {
	w.app.CrashNotify = enabled
	w.saveConfig()
	w.syncCrashMenu()
}

// syncCrashMenu 让菜单勾选状态与实际配置一致。
func (w *mainWindow) syncCrashMenu() {
	if w.actionCrashNotify != nil {
		_ = w.actionCrashNotify.SetChecked(w.app.CrashNotify)
	}
	if w.actionCrashSound != nil {
		_ = w.actionCrashSound.SetChecked(w.app.CrashSound)
		_ = w.actionCrashSound.SetEnabled(w.app.CrashNotify)
	}
	if w.actionCrashBalloon != nil {
		_ = w.actionCrashBalloon.SetChecked(w.app.CrashBalloon)
		_ = w.actionCrashBalloon.SetEnabled(w.app.CrashNotify)
	}
}

// testCrashNotify 立即触发一次提醒，方便确认声音和气泡是否正常。
func (w *mainWindow) testCrashNotify() {
	if !w.app.CrashNotify {
		walk.MsgBox(w.mw, "崩溃提醒已关闭",
			"请先勾选「启用崩溃提醒」。", walk.MsgBoxIconInformation)
		return
	}
	if w.app.CrashSound {
		beepWarning()
	}
	if w.app.CrashBalloon && w.tray != nil {
		_ = w.tray.ShowWarning("测试提醒",
			"这是崩溃提醒的示例效果。程序异常退出时会这样提示。")
	}
	if !w.app.CrashSound && !w.app.CrashBalloon {
		walk.MsgBox(w.mw, "没有可用的提醒方式",
			"提示音和气泡都已关闭。", walk.MsgBoxIconInformation)
	}
}

// buildLogFileItems 构建「日志文件」子菜单。
//
// 日志按天分割写入独立文件，方便事后排查；保留天数可调，
// 避免长期运行把磁盘占满。
func (w *mainWindow) buildLogFileItems() []dcl.MenuItem {
	return []dcl.MenuItem{
		dcl.Action{
			AssignTo:  &w.actionLogToFile,
			Text:      "写入日志文件（按天分割）",
			Checkable: true,
			Checked:   w.app.LogToFile,
			OnTriggered: func() {
				w.app.LogToFile = w.actionLogToFile.Checked()
				w.saveConfig()
				w.refreshLogWriters()
				w.syncLogMenu()
			},
		},
		dcl.Separator{},
		dcl.Action{
			AssignTo:    &w.actionLogKeep7,
			Text:        "保留 7 天",
			Checkable:   true,
			Checked:     w.app.LogKeepDays == 7,
			OnTriggered: func() { w.setLogKeepDays(7) },
		},
		dcl.Action{
			AssignTo:    &w.actionLogKeep30,
			Text:        "保留 30 天",
			Checkable:   true,
			Checked:     w.app.LogKeepDays == 30,
			OnTriggered: func() { w.setLogKeepDays(30) },
		},
		dcl.Action{
			AssignTo:    &w.actionLogKeep90,
			Text:        "保留 90 天",
			Checkable:   true,
			Checked:     w.app.LogKeepDays == 90,
			OnTriggered: func() { w.setLogKeepDays(90) },
		},
		dcl.Action{
			AssignTo:    &w.actionLogKeepForever,
			Text:        "永久保留",
			Checkable:   true,
			Checked:     w.app.LogKeepDays == 0,
			OnTriggered: func() { w.setLogKeepDays(0) },
		},
		dcl.Separator{},
		dcl.Action{
			Text:        "打开日志目录",
			OnTriggered: func() { openLogFolder() },
		},
	}
}

// setLogKeepDays 更新保留天数并立即清理过期文件。
func (w *mainWindow) setLogKeepDays(days int) {
	w.app.LogKeepDays = days
	w.saveConfig()
	w.refreshLogWriters()
	w.syncLogMenu()
}

// syncLogMenu 让日志菜单的勾选状态与配置一致。
func (w *mainWindow) syncLogMenu() {
	if w.actionLogToFile != nil {
		_ = w.actionLogToFile.SetChecked(w.app.LogToFile)
	}
	enabled := w.app.LogToFile
	pairs := []struct {
		action *walk.Action
		days   int
	}{
		{w.actionLogKeep7, 7},
		{w.actionLogKeep30, 30},
		{w.actionLogKeep90, 90},
		{w.actionLogKeepForever, 0},
	}
	for _, pair := range pairs {
		if pair.action == nil {
			continue
		}
		_ = pair.action.SetChecked(w.app.LogKeepDays == pair.days)
		_ = pair.action.SetEnabled(enabled)
	}
}

// openNotifySettings 打开机器人通知与卡死检测设置。
func (w *mainWindow) openNotifySettings() {
	if !showNotifyDialog(w.mw, w.app) {
		return
	}
	w.saveConfig()
	w.refreshLogWriters()
}

// openLogFolder 在资源管理器中打开日志根目录。
func openLogFolder() {
	dir, err := logDir()
	if err != nil {
		return
	}
	_ = os.MkdirAll(dir, 0o755)
	_ = execCommand("explorer.exe", dir)
}

// ---------------------------------------------------------------- 机器人通知

// onRunnerExit 处理进程退出事件，按配置推送到机器人。
//
// 用户主动停止不通知；启动即失败与运行中崩溃分别对应不同事件类型。
func (w *mainWindow) onRunnerExit(r *Runner, info ExitInfo) {
	if info.Requested {
		return // 主动停止，不算异常
	}
	event := EventCrash
	detail := fmt.Sprintf("退出码 %d，已运行 %s", info.ExitCode, formatDurationShort(info.RunDuration))
	if info.StartFailed {
		event = EventStartFailed
		detail = fmt.Sprintf("启动后 %s 即退出（退出码 %d）",
			formatDurationShort(info.RunDuration), info.ExitCode)
	}
	w.pushNotify(r, event, detail)
}

// pushNotify 组装并异步发送一条机器人通知。
//
// 发送走独立 goroutine 且带超时，网络慢或机器人不可用时
// 不会拖住界面，也不会影响被管理的程序。
func (w *mainWindow) pushNotify(r *Runner, event NotifyEvent, detail string) {
	// 配置快照：用户可能在通知发送过程中修改设置，
	// goroutine 直接引用全局配置会产生数据竞争。
	cfg := w.app.Notify
	program := r.Config()
	if !cfg.wants(event, program) {
		return
	}
	if w.notifier == nil {
		return
	}

	// 冷却去重：崩溃后自动重启的程序会周期性失败，
	// 每失败一次就发一条会把群刷爆。按「程序 + 事件」分别计时。
	now := time.Now()
	key := program.ID + "|" + string(event)
	if w.notifySentAt == nil {
		w.notifySentAt = map[string]time.Time{}
	}
	if last, ok := w.notifySentAt[key]; ok && now.Sub(last) < w.app.crashCooldown() {
		return
	}
	w.notifySentAt[key] = now

	hostname, _ := os.Hostname()
	msg := NotifyMessage{
		Event:      event,
		Program:    program.Name,
		Detail:     detail,
		LogTail:    r.LogTail(cfg.LogTailLines),
		OccurredAt: now,
		Hostname:   hostname,
	}

	go func() {
		if err := w.notifier.Send(&cfg, program, msg); err != nil {
			// 通知失败只写本地日志，避免影响程序运行。
			r.appendLog("=== 机器人通知发送失败：" + err.Error())
		}
	}()
}

// formatDurationShort 把运行时长格式化成「1小时23分」这类简短形式。
func formatDurationShort(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%d 秒", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%d 分 %d 秒", int(d.Minutes()), int(d.Seconds())%60)
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%d 小时 %d 分", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%d 天 %d 小时", int(d.Hours())/24, int(d.Hours())%24)
}

// ---------------------------------------------------------------- Web 管理

// startWebIfEnabled 按配置启动 Web 服务。
//
// 首次启用时自动生成随机密码并保存——没有密码的局域网管理页面
// 风险太大，不允许留空。
func (w *mainWindow) startWebIfEnabled() {
	if w.web == nil || !w.app.WebEnabled {
		return
	}
	if err := w.web.Start(w.app.WebPort); err != nil {
		walk.MsgBox(w.mw, "Web 管理启动失败",
			"端口 "+strconv.Itoa(w.app.WebPort)+" 无法监听：\n"+err.Error()+
				"\n\n可在「选项 → Web 管理」里换一个端口。",
			walk.MsgBoxIconWarning)
	}
}

// toggleWeb 开关 Web 管理。开启前确保密码已生成。
func (w *mainWindow) toggleWeb(enabled bool) {
	if w.web == nil {
		return
	}
	if !enabled {
		w.web.Stop()
		w.app.WebEnabled = false
		w.saveConfig()
		w.syncWebMenu()
		return
	}

	password, generated := w.app.ensureWebPassword()
	if generated {
		w.saveConfig()
	}
	if err := w.web.Start(w.app.WebPort); err != nil {
		walk.MsgBox(w.mw, "启动失败",
			"端口 "+strconv.Itoa(w.app.WebPort)+" 无法监听：\n"+err.Error(),
			walk.MsgBoxIconError)
		w.app.WebEnabled = false
		w.saveConfig()
		w.syncWebMenu()
		return
	}
	w.app.WebEnabled = true
	w.saveConfig()
	w.syncWebMenu()

	if generated {
		walk.MsgBox(w.mw, "Web 管理已启用",
			"已生成随机访问密码：\n\n    "+password+
				"\n\n可用地址：\n"+w.webAccessHint()+
				"\n\n密码保存在配置文件中，可在菜单里重置。",
			walk.MsgBoxIconInformation)
	}
}

// webAccessHint 列出可访问页面的地址。
func (w *mainWindow) webAccessHint() string {
	lines := []string{"    http://127.0.0.1:" + strconv.Itoa(w.app.WebPort) + "/  （本机）"}
	for _, ip := range LocalAddresses() {
		lines = append(lines, "    http://"+ip+":"+strconv.Itoa(w.app.WebPort)+"/  （局域网）")
	}
	return strings.Join(lines, "\n")
}

// syncWebMenu 让菜单勾选状态与配置一致。
func (w *mainWindow) syncWebMenu() {
	if w.actionWeb != nil {
		_ = w.actionWeb.SetChecked(w.app.WebEnabled)
	}
}

// openWebSettings 打开 Web 管理设置对话框。
func (w *mainWindow) openWebSettings() {
	if showWebDialog(w.mw, w.app, w) {
		w.saveConfig()
	}
}

// resetWebPassword 生成新密码并提示用户。
func (w *mainWindow) resetWebPassword() (string, error) {
	old := w.app.WebPassword
	w.app.WebPassword = randomPassword(12)
	if err := w.app.save(); err != nil {
		w.app.WebPassword = old
		return "", err
	}
	if w.web != nil {
		// 密码变更后所有旧会话立即失效。
		w.web.Stop()
		if w.app.WebEnabled {
			if err := w.web.Start(w.app.WebPort); err != nil {
				return w.app.WebPassword, err
			}
		}
	}
	return w.app.WebPassword, nil
}
