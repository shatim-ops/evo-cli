// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// Cobra registers __complete only inside ExecuteContextC. Give the
// startup probe its own placeholder so Find handles leading flags and
// their values exactly as in the executable tree, even before migration.
func probeLocal(args []string) (*cobra.Command, []string) {
	if !slices.Contains(args, "context") && !slices.Contains(args, cobra.ShellCompRequestCmd) && !slices.Contains(args, cobra.ShellCompNoDescRequestCmd) {
		return nil, nil
	}
	root := &cobra.Command{Use: "evo"}
	probeRootFlags(root)
	configure := &cobra.Command{Use: "configure"}
	// Find would otherwise consume "context" as the flag's value.
	configure.Flags().Bool("secret-stdin", false, "")
	configure.InitDefaultHelpFlag()
	configure.AddCommand(&cobra.Command{Use: "context"})
	root.AddCommand(configure, &cobra.Command{
		Use:     cobra.ShellCompRequestCmd,
		Aliases: []string{cobra.ShellCompNoDescRequestCmd},
	})
	cmd, rest, _ := root.Find(args)
	return cmd, rest
}

func localReadOnly(args []string) bool {
	cmd, _ := probeLocal(args)
	return localReadOnlyCommand(cmd)
}

// Completion itself must skip startup side effects. For module loading
// and cloud suggestions the same rule applies to the target command.
func localReadOnlyCommand(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	_, sub, _ := strings.Cut(cmd.CommandPath(), " ")
	switch sub {
	case "configure context", cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
		return true
	}
	return false
}

// localCommand is a command of the CLI that calls no registry tool, and why.
type localCommand struct {
	Path   string // as cobra's CommandPath: "evo configure list"
	Reason string // in Russian: it goes to docs/commands.md (REQ-10)
}

// localCommands is the closed list of the commands that call no tool
// (docs/internal/cli-mcp-parity/spec.md, REQ-2; owner's decision Q2): every
// other command is built from a tool's CLISpec. TestParity_CommandsAndTools
// fails on a command that is neither, and on an entry that is no command.
var localCommands = []localCommand{
	{"evo cleanup", "локальная сверка квитанций незавершённой уборки в текущем каталоге"},
	{"evo cleanup receipts", "читает квитанции плавающих IP в каталоге владельца"},
	{"evo cleanup resolve", "владелец подтверждает исход конкретного запроса по независимому свидетельству и записывает его в локальный state"},
	{"evo configure", "пишет ключ доступа в профиль на диске той машины, где стоит evo; MCP-клиент ключей не передаёт по контракту (docs/mcp.md)"},
	{"evo intent", "локальные квитанции рабочей папки и решение человека у терминала"},
	{"evo intent close", "ручное решение оператора об одной версии квитанции на его машине (Unix)"},
	{"evo login", "вход человека в браузере и страница согласия на loopback-порту его машины; ключ записывается в профиль на диске; у MCP-сервера инструмента нет — браузер и порт на машине человека"},
	{"evo logout", "удаляет ключ, созданный evo login, его же токеном, и профиль на диске той машины, где стоит evo"},
	{"evo configure context", "показывает настройки и их источники на этой машине без чтения ключей и обращения к облаку"},
	{"evo configure list", "читает профили с диска"},
	{"evo configure delete", "удаляет профиль с диска"},
	{"evo configure s3", "пишет ключи S3 в профиль на диске той машины, где стоит evo, из его ключа доступа; MCP-клиент ключей не передаёт по контракту (docs/mcp.md)"},
	{"evo project", "группа: project use — локальная, project list — команда org_projects"},
	{"evo project use", "пишет проект в профиль на диске"},
	{"evo init", "интерактивно выбирает зону и образ и пишет .evo.yaml в текущий каталог"},
	{"evo verify", "TCP/HTTP-проверки портов развёрнутого приложения с машины оператора: с хоста сервера MCP результат был бы другим"},
	{"evo version", "версия бинаря; MCP отдаёт её в initialize.serverInfo"},
	{"evo completion", "скрипты автодополнения оболочки; к облаку не обращается"},
	{"evo completion bash", "скрипт автодополнения bash"},
	{"evo completion zsh", "скрипт автодополнения zsh"},
	{"evo completion fish", "скрипт автодополнения fish"},
	{"evo completion powershell", "скрипт автодополнения PowerShell"},
	{"evo mcp", "сам сервер MCP"},
	{"evo mcp healthcheck", "проверка живости сервера MCP (HEALTHCHECK Docker-образа)"},
	{"evo tools", "доступ к реестру инструментов"},
	{"evo tools list", "список инструментов реестра"},
	{"evo tools describe", "описание и схема инструмента"},
	{"evo tools call", "универсальный вызов любого инструмента"},
	{"evo agent setup", "пишет настройки MCP-клиента (и правила для агента) в файлы на машине пользователя: у сервера MCP такого действия по природе нет"},
	// The session journal: D46.
	{"evo diag", "журнал сессии evo — файл на машине, где стоит evo; клиенту MCP-сервера до него дела нет"},
	{"evo diag on", "включает журнал сессии в config.yaml"},
	{"evo diag off", "выключает журнал сессии в config.yaml"},
	{"evo diag status", "читает файл журнала сессии"},
	{"evo diag export", "копирует файл журнала сессии для передачи"},
	{"evo crew", "титры"},
	{"evo help", "справка cobra"},
}
