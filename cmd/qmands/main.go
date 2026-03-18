package main

import (
	"log"

	tea "github.com/charmbracelet/bubbletea"
	"qmands/internal/model"
)

func main() {
	m := model.New()
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	if _, err := p.Run(); err != nil {
		log.Fatal(err)
	}
}
