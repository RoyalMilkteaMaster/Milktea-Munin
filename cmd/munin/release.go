package main

import (
	"flag"
	"fmt"
	"io"
	"strings"

	"milktea-munin/release"
)

func init() {
	commands["release-check-source"] = command{"發行維護：檢查會公開的原始碼清單與內容", runReleaseCheckSource}
	commands["release-check-package"] = command{"發行維護：檢查待發行包只含核准內容", runReleaseCheckPackage}
	commands["release-build"] = command{"發行維護：在本機建立發行包，不會上傳", runReleaseBuild}
}

func markerFlag(flags *flag.FlagSet) *[]string {
	markers := &[]string{}
	flags.Func("marker", "內容不得出現的私人文字，可重複指定", func(value string) error {
		*markers = append(*markers, value)
		return nil
	})
	return markers
}

func runReleaseCheckSource(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("release-check-source", flag.ContinueOnError)
	flags.SetOutput(stderr)
	markers := markerFlag(flags)
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() != 1 {
		fmt.Fprintln(stderr, "用法：munin release-check-source [--marker <文字>] <原始碼目錄>")
		return exitUsage
	}
	names, problems, err := release.CheckSource(flags.Arg(0), *markers)
	if err != nil {
		fmt.Fprintln(stderr, "檢查未完成：", err)
		return exitFailed
	}
	if len(problems) > 0 {
		fmt.Fprintf(stdout, "未通過，共 %d 個檔案，%d 個問題：\n  %s\n", len(names), len(problems), strings.Join(problems, "\n  "))
		return exitFailed
	}
	fmt.Fprintf(stdout, "通過，共 %d 個檔案。未檢查過去的 Git 歷史。\n", len(names))
	return exitOK
}

func runReleaseCheckPackage(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("release-check-package", flag.ContinueOnError)
	flags.SetOutput(stderr)
	markers := markerFlag(flags)
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() == 0 {
		fmt.Fprintln(stderr, "用法：munin release-check-package [--marker <文字>] <發行包.zip>...")
		return exitUsage
	}
	code := exitOK
	for _, file := range flags.Args() {
		names, problems, err := release.CheckPackage(file, *markers)
		switch {
		case err != nil:
			fmt.Fprintln(stderr, "檢查未完成：", err)
			code = exitFailed
		case len(problems) > 0:
			fmt.Fprintf(stdout, "未通過：%s\n  %s\n", file, strings.Join(problems, "\n  "))
			code = exitFailed
		default:
			fmt.Fprintf(stdout, "通過：%s\n  %s\n", file, strings.Join(names, "\n  "))
		}
	}
	return code
}

func runReleaseBuild(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("release-build", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", ".", "原始碼目錄")
	out := flags.String("out", "dist", "輸出目錄，預設已由 .gitignore 排除")
	number := flags.String("version", "", "版本，格式為 vX.Y.Z")
	source := flags.String("source", "", "寫入執行檔的版本來源網址")
	platforms := flags.String("platform", "", "以逗號分隔的 系統/架構，例如 linux/amd64,windows/amd64")
	markers := markerFlag(flags)
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || *number == "" || *source == "" || *platforms == "" {
		fmt.Fprintln(stderr, "用法：munin release-build --version <vX.Y.Z> --source <網址> --platform <系統/架構,...> [--root <目錄>] [--out <目錄>] [--marker <文字>]")
		return exitUsage
	}
	target, err := release.Build(*root, *out, *number, *source, strings.Split(*platforms, ","), *markers)
	if err != nil {
		fmt.Fprintln(stderr, "未建立發行包：", err)
		return exitFailed
	}
	fmt.Fprintf(stdout, "已建立並通過檢查：%s\n尚未發布。\n", target)
	return exitOK
}
