// Package resources implements tend's built-in resource types.
package resources

import "github.com/pimlicolabs/tendctl/pkg/resource"

// Registry returns every built-in resource type.
func Registry() resource.Registry {
	return resource.NewRegistry(
		File,
		FileLine,
		FileBlock,
		FileReplace,
		Directory,
		Symlink,
		Download,
		Archive,
		AptRepository,
		AptPackage,
		Debconf,
		DnfPackage,
		DnfRepository,
		SnapPackage,
		FlatpakRemote,
		FlatpakPackage,
		PythonVenv,
		PipPackage,
		Group,
		User,
		AuthorizedKey,
		KnownHost,
		GitConfig,
		GitRepo,
		GitBareRepo,
		Exec,
		SystemdService,
		CronJob,
		CronEnv,
		SupervisorProgram,
		Hostname,
		HostsEntry,
		Timezone,
		Locale,
		SystemLocale,
		Sysctl,
		KernelModule,
		Mount,
		SwapFile,
		Firewall,
		FirewallPort,
		SELinuxBoolean,
		SELinuxFileContext,
		SELinuxPort,
	)
}
