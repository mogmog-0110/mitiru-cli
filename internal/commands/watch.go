package commands

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mogmog-0110/mitiru-cli/internal/console"
	"github.com/fsnotify/fsnotify"
	"github.com/mogmog-0110/mitiru-cli/internal/build"
	"github.com/mogmog-0110/mitiru-cli/internal/config"
	"github.com/spf13/cobra"
)

// 変更されたら DLL rebuild を trigger すべき file 拡張子。
// それ以外 (例 assets/ 配下の .rml, .rcss, .png) は deploy へ同期すれば走行中の engine が
// 読み直すので、rebuild しない。
var cppExts = map[string]bool{
	".cpp": true, ".cc": true, ".cxx": true,
	".h": true, ".hpp": true, ".hxx": true,
	".inl": true,
}

func newWatchCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Run with hot reload — rebuild on src/ change, the running game swaps the DLL live",
		Long: `'mitiru watch' is the editor loop. It builds and launches the game
once via mitiru_host --watch, then rebuilds on every src/ change. The
host detects the new DLL by mtime and reloads it in place — gameplay
state survives the swap.

  src/**/*.{cpp,h,hpp,...} change → rebuild DLL → host hot-reloads
  assets/**/*.{rml,rcss,png,...}  → synced to the deploy dir; the engine reloads it
                                    (JSON and models also reach the game as asset.reloaded;
                                     [run] watch_assets = false in mitiru.toml turns it off)

Press Ctrl-C to stop watching (also closes the game window). Saves
during a rebuild are coalesced so a burst of writes only triggers one
build.

With --inspect, also launches a tool window once alongside the game
(bare --inspect = gameplay inspector; or a name: perf, inspector,
rewind, mixer, scene, replay, input, story, side_state, ai, nav,
anim).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			page, err := resolveInspectPage(runInspectArg, args)
			if err != nil {
				return err
			}
			runInspectPage = page
			return runWatch()
		},
	}
	cmd.Flags().BoolVar(&buildRelease, "release", false, "use Release configuration for rebuilds")
	cmd.Flags().StringVar(&buildConfigName, "config", "",
		"explicit CMake configuration (Debug|Release|RelWithDebInfo)")
	cmd.Flags().StringVar(&buildGenerator, "generator", "",
		"explicit CMake generator (default is Ninja)")
	cmd.Flags().StringVar(&runInspectArg, "inspect", "",
		"also open a tool window: perf|inspector|rewind|mixer|scene|replay|input|story|side_state|ai|nav|anim (bare --inspect = gameplay inspector)")
	cmd.Flags().Lookup("inspect").NoOptDefVal = "inspect"
	return cmd
}

func runWatch() error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("watch: getwd: %w", err)
	}

	// エラーファイル protocol 用に project root を先に確定する (build 失敗時でも
	// <root>/build/.mitiru_build_error.txt の置き場所が要る)。
	_, projectRoot, err := config.FindManifest(cwd)
	if err != nil {
		return err
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("ファイルの監視を始められません (%w)。", err)
	}
	defer watcher.Close()

	// src/ + assets/ を walk し、watcher が追う必要のある全 directory を追加する。
	for _, sub := range []string{"src", "assets"} {
		root := filepath.Join(cwd, sub)
		if _, err := os.Stat(root); err != nil {
			continue
		}
		if err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if info.IsDir() {
				_ = watcher.Add(p)
			}
			return nil
		}); err != nil {
			return fmt.Errorf("%s の中を調べられません (%w)。", root, err)
		}
	}

	console.Verbosef("mitiru watch: watching %s (src/ rebuilds the DLL, assets/ is copied to the deploy dir)\n", cwd)

	state := newGameState(projectRoot)
	state.srcAssetsDir = filepath.Join(cwd, "assets")  // データ資産 live 同期の元
	defer state.stop()

	// 初回 build + host を --watch で launch する。以降の DLL swap は host が内部で
	// すべて処理する — 後続の rebuild は disk 上の DLL を更新するだけでよく、
	// host は relaunch しない。
	if err := state.firstBuildAndLaunch(); err != nil {
		return err
	}

	// build request は直列化された goroutine に集約され、save の burst が 1 回の
	// rebuild に collapse される。さらに長い build 中も fsnotify の Events channel が
	// drain され続ける。
	buildReq := make(chan struct{}, 1)
	go func() {
		for range buildReq {
			console.Verbosef("mitiru watch: rebuilding\n")
			if err := state.rebuildOnly(); err != nil {
				fmt.Fprintf(os.Stderr, "%v\n", err)
			}
		}
	}()
	requestBuild := func() {
		select {
		case buildReq <- struct{}{}:
		default:
			// 既に 1 件 queue 済み。worker は in-flight な build 完了後に
			// 最新の source を拾う。
		}
	}

	// Debounce: save event の burst を 1 回の rebuild request に coalesce する。
	var (
		debounceMu   sync.Mutex
		pendingTimer *time.Timer
	)
	schedule := func() {
		debounceMu.Lock()
		defer debounceMu.Unlock()
		if pendingTimer != nil { pendingTimer.Stop() }
		pendingTimer = time.AfterFunc(300*time.Millisecond, func() {
			requestBuild()
		})
	}

	// Ctrl-C / ゲーム窓クローズで watch セッション全体を畳む。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)

	for {
		select {
		case <-state.exited:
			console.Verbosef("mitiru watch: the game window closed; stopping\n")
			return nil
		case <-sigCh:
			console.Verbosef("mitiru watch: Ctrl-C; stopping\n")
			return nil
		case ev, ok := <-watcher.Events:
			if !ok { return nil }
			// 新規作成された subdirectory も watch する。
			if ev.Op&fsnotify.Create != 0 {
				if st, err := os.Stat(ev.Name); err == nil && st.IsDir() {
					_ = watcher.Add(ev.Name)
				}
			}
			if shouldTrigger(ev.Name, ev.Op) {
				console.Verbosef("mitiru watch: %s changed\n", filepath.Base(ev.Name))
				schedule()
			} else if state.shouldSyncAsset(ev.Name, ev.Op) {
				// データ資産 (.lvl 等) は rebuild せず deploy へコピー → 走行中ゲームが拾う。
				if err := state.syncAsset(ev.Name); err != nil {
					fmt.Fprintf(os.Stderr, "%s を実行中のゲームへ写せませんでした (%v)。\n", filepath.Base(ev.Name), err)
				} else {
					console.Verbosef("mitiru watch: copied %s to the deploy dir\n", filepath.Base(ev.Name))
				}
			}
		case err, ok := <-watcher.Errors:
			if !ok { return nil }
			fmt.Fprintf(os.Stderr, "ファイルの監視でエラーが起きました (%v)。\n", err)
		}
	}
}

func shouldTrigger(path string, op fsnotify.Op) bool {
	// write / create / rename のみに反応する。chmod だけは無視。
	if op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 {
		return false
	}
	// asset hot reload は engine 自身が面倒を見る。こちらは C++ 変更時のみ restart する。
	ext := strings.ToLower(filepath.Ext(path))
	if !cppExts[ext] { return false }
	// editor は気にしなくてよい temp / swap file をしばしば書き出す。
	base := filepath.Base(path)
	if strings.HasPrefix(base, ".") || strings.HasSuffix(base, "~") {
		return false
	}
	return true
}

// gameState は現在実行中のゲーム (と任意の inspector child) を保持する。
// 各 rebuild は新 process を spawn する前に旧 process を kill する。
type gameState struct {
	mu          sync.Mutex
	game        *exec.Cmd
	insp        *exec.Cmd
	exited      chan struct{} // host(ゲーム) process が終了したら close される
	exitOnce    sync.Once
	projectRoot string // エラーファイル (build/.mitiru_build_error.txt) の anchor

	// データ資産 (.lvl 等) を rebuild 無しで source→deploy 同期するための path。
	// deploy はソースのコピーなので、走行中ゲームに届けるにはコピーが要る。
	srcAssetsDir    string // <cwd>/assets
	deployAssetsDir string // <DeployDir>/<project>/assets (firstBuildAndLaunch で確定)
}

// shouldSyncAsset は cpp 以外の assets/ 配下ファイル変更 (= rebuild 不要なデータ資産) か判定する。
func (s *gameState) shouldSyncAsset(path string, op fsnotify.Op) bool {
	if op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 {
		return false
	}
	if s.srcAssetsDir == "" || s.deployAssetsDir == "" {
		return false
	}
	if !strings.HasPrefix(path, s.srcAssetsDir) {
		return false
	}
	base := filepath.Base(path)
	if strings.HasPrefix(base, ".") || strings.HasSuffix(base, "~") {
		return false // editor の temp/swap
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// syncAsset は変更されたソース資産を deploy の同じ相対位置へコピーする。
// ゲーム側 (.lvl の mtime 監視など) が deploy 側の変更を拾って走行中に反映する。
func (s *gameState) syncAsset(srcPath string) error {
	rel, err := filepath.Rel(s.srcAssetsDir, srcPath)
	if err != nil {
		return err
	}
	dst := filepath.Join(s.deployAssetsDir, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func newGameState(projectRoot string) *gameState {
	return &gameState{exited: make(chan struct{}), projectRoot: projectRoot}
}

// buildCapturingErrors は build 出力を console + buffer に tee し、失敗時は
// エラー行を抽出してエラーファイルへ書く / 成功時は削除する。host (engine) が
// このファイルの存在をポーリングしてゲーム画面にエラー帯を出し入れする。
func (s *gameState) buildCapturingErrors() (*buildResult, error) {
	var buf bytes.Buffer
	res, err := runBuildTo(io.MultiWriter(os.Stdout, &buf), io.MultiWriter(os.Stderr, &buf))
	if err != nil {
		if werr := build.WriteBuildErrorFile(s.projectRoot, buf.String()); werr != nil {
			fmt.Fprintf(os.Stderr, "ビルドエラーをゲーム画面に出すためのファイルを書けませんでした (%v)。\n", werr)
		}
		return res, err
	}
	build.ClearBuildErrorFile(s.projectRoot)
	return res, nil
}

// markExited は host の終了を一度だけ通知する。
func (s *gameState) markExited() { s.exitOnce.Do(func() { close(s.exited) }) }

func (s *gameState) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.insp != nil && s.insp.Process != nil {
		_ = s.insp.Process.Kill()
		_, _ = s.insp.Process.Wait()
		s.insp = nil
	}
	if s.game != nil && s.game.Process != nil {
		_ = s.game.Process.Kill()
		_, _ = s.game.Process.Wait()
		s.game = nil
	}
}

// firstBuildAndLaunch は初回 DLL build を行い、mitiru_host を --watch 付きで spawn
// する。後続の rebuild は host 自身の DLL mtime polling に依存するため、host process
// は `mitiru watch` の生存期間中ちょうど 1 回だけ launch される。
func (s *gameState) firstBuildAndLaunch() error {
	result, err := s.buildCapturingErrors()
	if err != nil {
		return err
	}
	art := result.Artifacts
	// deploy 側 assets の場所を確定 (<DeployDir>/<project>/assets)。.lvl 等の live 同期先。
	s.deployAssetsDir = filepath.Join(art.DeployDir, filepath.Dir(art.DllRel), "assets")

	console.Verbosef("Launching %s %s --watch\n",
		filepath.Base(art.HostExePath), art.DllRel)

	// mitiru.toml の [window] サイズ / [font] atlas も host へ渡す (run と同じ)。
	watchArgs := append([]string{art.DllRel, "--watch"}, tomlHostArgs()...)
	// リビルド失敗時のエラー帯: host にエラーファイルの場所を教える。engine が
	// 存在をポーリングし、ファイルがある間だけゲーム画面上部に帯を描く。
	watchArgs = append(watchArgs, "--error-file", build.BuildErrorFilePath(s.projectRoot))
	// 配置した assets/ を host にも見させ、調整値の JSON の書き換えをゲームへ届ける
	watchArgs = append(watchArgs, watchAssetsArgs(result.Config, art, result.EngineRoot)...)
	cmd := exec.Command(art.HostExePath, watchArgs...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	cmd.Dir = art.DeployDir
	// Debug CRT 解決のため VS toolchain PATH を前置 (R-01、run と同じ)。
	cmd.Env = build.HostEnv()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s を起動できません (%w)。", art.HostExePath, err)
	}

	s.mu.Lock()
	s.game = cmd
	s.mu.Unlock()

	// host(ゲーム窓) が終了したら watch セッション全体を畳めるよう監視する。
	// 異常終了時は exit code を 16 進デコードして原因ヒントを出す (R-02)。
	go func() {
		err := cmd.Wait()
		if exitErr, ok := err.(*exec.ExitError); ok {
			fmt.Fprintf(os.Stderr, "%s\n",
				hostExitMessage(filepath.Base(art.HostExePath), exitErr.ExitCode()))
		}
		s.markExited()
	}()

	if runInspectPage != "" {
		insp, err := startInspectorChild(cmd.Process.Pid, runInspectPage)
		if err != nil {
			fmt.Fprintf(os.Stderr, "--inspect のウィンドウを開けませんでした。%v。\n", err)
		} else {
			s.mu.Lock()
			s.insp = insp
			s.mu.Unlock()
		}
	}
	return nil
}

// rebuildOnly は build を再実行する。host (firstBuildAndLaunch で 1 回 launch 済み)
// が DLL mtime を poll し in-place で reload する — gameplay state は swap を生き延びる。
// 失敗時はエラーファイルが書かれ、ゲーム画面に帯が出る (成功で消える)。
func (s *gameState) rebuildOnly() error {
	_, err := s.buildCapturingErrors()
	return err
}
