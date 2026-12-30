package conf

import (
	"fmt"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/perfect-panel/ppanel-node/common/logx"
)

func (p *Conf) Watch(filePath string, reload func()) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("new watcher error: %s", err)
	}
	go func() {
		var pre time.Time
		defer watcher.Close()
		for {
			select {
			case e := <-watcher.Events:
				if e.Has(fsnotify.Chmod) {
					continue
				}
				if pre.Add(10 * time.Second).After(time.Now()) {
					continue
				}
				pre = time.Now()
				go func() {
					time.Sleep(5 * time.Second)
					logx.Component("watcher").Info("config file changed")
					reload()
				}()
			case err := <-watcher.Errors:
				if err != nil {
					logx.Component("watcher").WithError(err).Error("config watcher failed")
				}
			}
		}
	}()
	err = watcher.Add(filePath)
	if err != nil {
		return fmt.Errorf("watch file error: %s", err)
	}
	return nil
}
