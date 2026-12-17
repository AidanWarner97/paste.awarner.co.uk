package main

import "time"

type paste struct {
	ID       string    `json:"id"`
	Created  time.Time `json:"created"`
	Expires  time.Time `json:"expires"`
	Size     int64     `json:"size"`
	Text     string    `json:"text"`
	DiskSize int64     `json:"-"`
}

type publicError struct {
	Status  int
	Message string
}

func (e *publicError) Error() string { return e.Message }

type pasteStore interface {
	settingsSnapshot() (settings, error)
	saveSettings(settings) error
	create(string) (paste, error)
	get(string) (paste, error)
	delete(string) error
	cleanup(time.Time) error
	listPastes(int) ([]paste, int, int64, error)
	adminPassword() (string, error)
	createAdmin(string) error
	changeAdmin(string, string) (bool, error)
}
