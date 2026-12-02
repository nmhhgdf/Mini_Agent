package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"
)

const approvalRefusal = "ERROR: 用户拒绝执行该命令（未运行）。不要重试同一条命令；可以改用只读工具，或说明需要用户手动执行。"

var stdinReader = bufio.NewReader(os.Stdin)

// askApproval 在终端询问是否执行一条命令；读不到输入时按拒绝处理（fail closed）。
func askApproval(command string) bool {
	fmt.Printf("\n[approval] 即将执行：%s\n允许吗？[y/N] ", command)
	line, err := stdinReader.ReadString('\n')
	if err != nil {
		fmt.Println("\n（没有读到输入，按拒绝处理）")
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}
