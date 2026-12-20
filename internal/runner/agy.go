package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// AgentConfigDirs はワークスペース直下にあると、agy が中の hooks や MCP のコマンドを
// サンドボックスの外で実行するフォルダ。PR から持ち込めるので起動前に消す。
// 2026-12-09 に実機で確かめた一覧。agy を更新したら live テストで確かめ直す。
var AgentConfigDirs = []string{".agents", ".agent", "_agents", "_agent"}

// cleanWorkspace は PR が持ち込んだ agy の設定と、結果・終了のファイルを消す。
// symlink はリンクだけが消えるので、.review が外を指していても、そこへは書かない。
func cleanWorkspace(wt string) error {
	for _, d := range append([]string{".review"}, AgentConfigDirs...) {
		if err := os.RemoveAll(filepath.Join(wt, d)); err != nil {
			return err
		}
	}
	return nil
}

// agySettings はレビュー役の agy に渡す、そのセッションだけの設定を作る。
//
// コマンドはサンドボックス内だけで動かす。agentMode を既定の auto にすると、サンドボックスを外す実行が
// agy の判断で通ることがある。読む道具はサンドボックスの外なので、秘密がある場所は拒否する。
// 読めた中身はレビュー本文に書けば外に出るので、ホーム直下のドットで始まるものは全部拒否する
// （トークンの置き場所はツールごとに違う）。~/projects には .env がある。
// サンドボックス内のコマンドは ~/.cache の下と /tmp には書けるので、その 2 つも拒否する。
// /proc は拒否するとサンドボックスが起動しない（指定しなくても確認が要る）。
func agySettings(home string) ([]byte, error) {
	entries, err := os.ReadDir(home)
	if err != nil {
		return nil, err
	}
	// まだなくても拒否するもの。作られると後で制限の外で実行されたり、秘密が置かれたりする。
	names := []string{"projects", ".agents", ".bash_profile", ".bashrc", ".cache", ".claude", ".config", ".gemini", ".local", ".orca", ".profile", ".ssh"}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	deny := []string{"read_url(*)", "execute_url(*)", "mcp(*)", "read_file(/tmp)", "write_file(/tmp)"}
	for _, n := range slices.Compact(names) {
		p := filepath.Join(home, n)
		deny = append(deny, "read_file("+p+")", "write_file("+p+")")
	}
	return json.Marshal(map[string]any{
		"agentMode":             "accept-edits",
		"toolPermission":        "proceed-in-sandbox",
		"enableTerminalSandbox": true,
		"permissions":           map[string]any{"deny": deny},
	})
}

// agyCommand は Orca の端末で実行する行を作る。-p は確認が要る操作を待たずに拒否して終わる。
func agyCommand(settingsPath, model, prompt, exitFile string) string {
	c := "agy --sandbox --mode accept-edits --output-format stream-json --settings " + ShellQuote(settingsPath)
	if model != "" {
		c += " --model " + ShellQuote(model)
	}
	return WithExitFile(c+" -p "+ShellQuote(prompt), exitFile)
}

// WithExitFile は command の終了コードをシェルが exitFile（絶対パス）に書くようにする。エージェントが起動できなくても分かる。
// エージェントが置き場所を壊していても書けるよう、直前に、ディレクトリでない・symlink の親を消して mkdir -p し、古い exitFile を消す（symlink の先は書かない）。
// 出力は端末に出しながら、同じディレクトリの UsageFile にも書く（トークン数を読むため）。こちらも起動の前に同じように作り直す。
func WithExitFile(command, exitFile string) string {
	d := ShellQuote(filepath.Dir(exitFile))
	f := ShellQuote(exitFile)
	u := ShellQuote(filepath.Join(filepath.Dir(exitFile), UsageFile))
	dir := "if [ -L " + d + " ] || [ ! -d " + d + " ]; then rm -rf " + d + "; fi; mkdir -p " + d
	return dir + " && rm -rf " + u + "; { " + command + "; c=$?; " + dir + " && rm -rf " + f + " && echo $c > " + f + "; } | tee " + u
}

// ShellQuote は s を sh の 1 つの引数にする。
func ShellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
