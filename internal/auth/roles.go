package auth

import "github.com/spf13/viper"

// AdminGroups returns the groups whose members manage every cluster. Without a
// configured one it is "cluster-admin", never an empty list: CheckUserGroups
// takes "no group required" as "everyone".
func AdminGroups() []string {
	if groups := viper.GetStringSlice("cluster.admin_groups"); len(groups) > 0 {
		return groups
	}
	return []string{"cluster-admin"}
}

// CreatorGroups returns the groups whose members may create clusters and change
// their own: the admins, unless others are configured.
func CreatorGroups() []string {
	if groups := viper.GetStringSlice("cluster.creator_groups"); len(groups) > 0 {
		return groups
	}
	return AdminGroups()
}
