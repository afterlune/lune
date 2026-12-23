package tools

import "regexp"

var highRiskCommandPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\brm\b[^;&|]*-(?:[a-z]*r[a-z]*|recursive)\b`),
	regexp.MustCompile(`(?i)\b(remove-item|del|erase|rmdir|rd)\b[^;&|]*(?:-recurse|/s\b|--recursive)`),
	regexp.MustCompile(`(?i)\b(find)\b[^;&|]*\s-delete\b`),
	regexp.MustCompile(`(?i)\brsync\b[^;&|]*--delete(?:-before|-during|-after|-excluded)?\b`),
	regexp.MustCompile(`(?i)\bgit\s+clean\b[^;&|]*(?:-[a-z]*f[a-z]*|--force\b)`),
	regexp.MustCompile(`(?i)\b(shred|srm)\b`),
	regexp.MustCompile(`(?i)\b(chmod|chown|chgrp|setfacl|icacls|takeown)\b[^;&|]*(?:\s-R\b|--recursive\b|/T\b|/reset\b)`),
	regexp.MustCompile(`(?i)\b(mkfs(?:\.[a-z0-9]+)?|wipefs|fdisk|sfdisk|parted|diskpart|format-volume|clear-disk|initialize-disk|bcdedit)\b`),
	regexp.MustCompile(`(?i)\bdd\b[^;&|]*\bof=/dev/`),
	regexp.MustCompile(`(?i)\b(set-mppreference|set-executionpolicy|iptables(?:-nft|-legacy)?\s+-F|nft\s+flush\s+ruleset|ufw\s+disable|netsh\s+advfirewall|systemctl\s+(enable|disable|mask)|sc(?:\.exe)?\s+(config|create|delete)|reg\s+(delete|add)|net\s+(user|localgroup)|(?:useradd|userdel|usermod|groupadd|groupdel|passwd|chpasswd)|efibootmgr|grub-install|update-grub)\b`),
	regexp.MustCompile(`(?i)(?:^|\s)(sudo|runas|start-process\s+[^;&|]*-verb\s+runas)(?:\s|$)`),
	regexp.MustCompile(`(?i)\bcmd(?:\.exe)?\b[^;&|]*/[ck](?:\s|$|")`),
	regexp.MustCompile(`(?i)(-encodedcommand|\b(?:invoke-expression|iex)\b|\bexec\s*\(|\beval\s*\(|\b(?:curl|wget|iwr|invoke-webrequest)\b[^;&|]*\|\s*(?:sh|bash|powershell|iex))`),
	regexp.MustCompile(`(?i)\b(?:sh|bash|zsh|dash|powershell|pwsh)(?:\.exe)?\b[^;&|]*\s-(?:c|command|encodedcommand)(?:\s|$)`),
	regexp.MustCompile(`(?i)\b(?:python(?:\d+(?:\.\d+)*)?|perl|ruby|node|php)\b[^;&|]*\s-(?:c|e|r)(?:\s|$)`),
}

var extremeDangerCommandPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:mkfs(?:\.[a-z0-9]+)?|wipefs|format-volume|clear-disk|initialize-disk|pvremove|vgremove|lvremove|zpool\s+destroy)\b`),
	regexp.MustCompile(`(?i)(?:^|[;&|]\s*)format(?:\.com)?\s+[^;&|]*(?:\b[a-z]:\\?|/fs:|/q\b)`),
	regexp.MustCompile(`(?i)\b(?:dd|shred|srm)\b[^;&|]*(?:\bof=)?\s*/dev/(?:sd[a-z]+\d*|nvme\d+n\d+(?:p\d+)?|vd[a-z]+\d*|xvd[a-z]+\d*|mmcblk\d+(?:p\d+)?|loop\d+)\b`),
	regexp.MustCompile(`(?i)\b(?:fdisk|sfdisk|parted|diskpart)\b[^;&|]*(?:\b(?:clean|format|delete\s+partition|remove\s+partition|mklabel|mkpart)\b)`),
	regexp.MustCompile(`(?i)\b(?:grub-install|update-grub)\b|\befibootmgr\b[^;&|]*\s-(?:B|b\s+\d+\s+-[Bb])\b|\bbcdedit\b[^;&|]*\s/(?:delete|set|deletevalue|import|store)\b`),
	regexp.MustCompile(`(?i)\b(?:set-mppreference|iptables(?:-nft|-legacy)?\s+-F|nft\s+flush\s+ruleset|ufw\s+disable|netsh\s+advfirewall\s+(?:reset|set\s+[^;&|]*state\s+off)|set-executionpolicy)\b`),
	regexp.MustCompile(`(?i)(?:^|\s)(?:sudo|doas|su|pkexec|runas|start-process\s+[^;&|]*-verb\s+runas)(?:\s|$)`),
	regexp.MustCompile(`(?i)\bsystemctl\s+(?:stop|disable|mask)\s+(?:firewalld|ufw|apparmor|selinux)(?:\s|$)`),
	regexp.MustCompile(`(?i)\b(?:rm|rmdir)\b[^;&|]*-(?:[a-z]*r[a-z]*|recursive)\b[^;&|]*(?:^|\s)(?:/|/(?:etc|boot|usr|bin|sbin|lib|lib64|var|root|proc|sys|dev)(?:/|\s|$))`),
	regexp.MustCompile(`(?i)\b(?:remove-item|del|erase|rmdir|rd)\b[^;&|]*(?:-recurse|/s\b|--recursive)[^;&|]*(?:^|\s)(?:[a-z]:\\(?:\s|$)|[a-z]:\\(?:windows|program files(?: \(x86\))?)(?:\\|\s|$))`),
}

var destructiveConfirmCommandPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:drop\s+(?:database|schema|table)|truncate\s+table)\b`),
	regexp.MustCompile(`(?i)\bdropdb\b`),
	regexp.MustCompile(`(?i)\b(?:flushall|flushdb)\b`),
	regexp.MustCompile(`(?i)\bdropdatabase\s*\(|\b(?:mongosh?|mongo)\b[^;&|]*\.drop\s*\(`),
	regexp.MustCompile(`(?i)\bprisma\s+migrate\s+reset\b`),
	regexp.MustCompile(`(?i)\brails\s+db:(?:drop|reset|purge)\b`),
	regexp.MustCompile(`(?i)\bartisan\s+(?:migrate:fresh|db:wipe)\b`),
	regexp.MustCompile(`(?i)\bmanage\.py\s+flush\b`),
	regexp.MustCompile(`(?i)\bsequelize(?:-cli)?\b[^;&|]*\bdb:drop\b`),
	regexp.MustCompile(`(?i)\bdocker(?:\s+compose|-compose)\b[^;&|]*\bdown\b[^;&|]*(?:\s-[a-z]*v[a-z]*|\s--volumes\b)`),
	regexp.MustCompile(`(?i)\bdocker\s+volume\s+(?:rm|remove|prune)\b`),
	regexp.MustCompile(`(?i)\bdocker\s+system\s+prune\b[^;&|]*--volumes\b`),
	regexp.MustCompile(`(?i)\bkubectl\s+delete\b[^;&|]*\b(?:pvc|pv|persistentvolumeclaim|persistentvolumeclaims|persistentvolume|persistentvolumes|namespace|namespaces|ns|statefulset|statefulsets|sts|deployment|deployments|deploy|all)\b`),
}

type commandRiskPolicy interface {
	ExtremeDangerCommandReason(string) string
	DestructiveConfirmReason(string) string
	HighRiskCommandReason(string) string
}

type defaultCommandPolicy struct{}

func (defaultCommandPolicy) ExtremeDangerCommandReason(command string) string {
	return ExtremeDangerCommandReason(command)
}

func (defaultCommandPolicy) DestructiveConfirmReason(command string) string {
	return DestructiveConfirmReason(command)
}

func (defaultCommandPolicy) HighRiskCommandReason(command string) string {
	return HighRiskCommandReason(command)
}

func DestructiveConfirmReason(command string) string {
	for _, pattern := range destructiveConfirmCommandPatterns {
		if pattern.MatchString(command) {
			return "the command performs an irreversible database, volume, or cluster deletion"
		}
	}
	return ""
}

func HighRiskCommandReason(command string) string {
	for _, pattern := range highRiskCommandPatterns {
		if pattern.MatchString(command) {
			return "the command may destroy data or modify sensitive system settings"
		}
	}
	return ""
}

func ExtremeDangerCommandReason(command string) string {
	for _, pattern := range extremeDangerCommandPatterns {
		if pattern.MatchString(command) {
			return "the command can irreversibly damage system storage, startup, security controls, or operating-system directories"
		}
	}
	return ""
}
