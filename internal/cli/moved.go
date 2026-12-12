package cli

import (
	"context"
	"fmt"
	"slices"

	"github.com/veksa/clowdr/internal/api"
)

// Features that moved out of clowdrd's core into official plugins (0.10.0): the CLI talks to a
// server of either kind.

// notServed is a server that does not serve a moved feature: it runs no plugin for it, or (no
// plugin host) it is too old.
type notServed struct{ msg string }

func (e *notServed) Error() string { return e.msg }

// updateServer is the advice for a clowdrd too old for a command.
const updateServer = "run install.sh again on the server"

// errNoPluginHost is a server that neither serves the feature itself nor runs plugins.
var errNoPluginHost = &notServed{"the server is too old for this: " + updateServer}

// noFeature is a server without feature, which plugin brings and no clowdrd before since had.
func noFeature(feature, plugin, since string) error {
	return &notServed{fmt.Sprintf("the server has no %s: clowctl plugin install %s (a clowdrd before %s has none: %s)", feature, plugin, since, updateServer)}
}

// movedServed tells who serves a feature that moved into plugin name: the core of an older
// clowdrd (legacy, which lists feature), or the plugin, which must be installed.
func movedServed(ctx context.Context, c *api.Client, feature, name string) (legacy bool, err error) {
	var v api.Version
	if err := c.Do(ctx, "GET", "/v1/version", nil, &v); err != nil {
		return false, err
	}
	switch {
	case slices.Contains(v.Features, feature):
		return true, nil
	case slices.Contains(v.Plugins, name):
		return false, nil
	case slices.Contains(v.Features, api.FeaturePluginHost):
		return false, &notServed{fmt.Sprintf("the server has no %s plugin: clowctl plugin install %s", name, name)}
	}
	return false, errNoPluginHost
}
