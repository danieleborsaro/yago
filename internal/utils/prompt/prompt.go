package prompt

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

func ConfirmTyped(input io.Reader, output io.Writer, question, want string) error {
	_, _ = fmt.Fprint(output, question)
	answer, _ := bufio.NewReader(input).ReadString('\n')
	if strings.TrimSpace(answer) != want {
		return fmt.Errorf("what was typed is not %q", want)
	}
	return nil
}
