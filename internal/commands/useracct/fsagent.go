package useracct

import (
	"opencli/internal/conf"
	"opencli/internal/sh"
)

const fsAgentUnit = "/etc/systemd/system/openpanel-fsagent@.socket"

// fsAgent turns the account's file agent socket on or off, a server without the units (before 2.0.40) is left alone
func fsAgent(context string, on bool) {
	if context == "" || !conf.IsFile(fsAgentUnit) {
		return
	}
	if on {
		sh.C("systemctl", "enable", "--now", "openpanel-fsagent@"+context+".socket").Quiet().Run()
		return
	}
	sh.C("systemctl", "disable", "--now", "openpanel-fsagent@"+context+".socket", "openpanel-fsagent@"+context+".service").Quiet().Run()
}
