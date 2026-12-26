//go:build !windows || !amd64

package ui

import "errors"

func openSystemAudioURL(string) (audioPlayer, error) {
	return nil, errors.New("当前平台不支持内置音频播放")
}
