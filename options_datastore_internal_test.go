package frame

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pitabwire/frame/v3/config"
	"github.com/pitabwire/frame/v3/datastore/pool"
)

// slowTrace is a tracing config distinct from the service configuration.
type slowTrace struct{}

func (slowTrace) CanDatabaseTraceQueries() bool                   { return true }
func (slowTrace) GetDatabaseSlowQueryLogThreshold() time.Duration { return time.Hour }

func applyPoolOptions(opts []pool.Option) *pool.Options {
	o := &pool.Options{}
	for _, opt := range opts {
		opt(o)
	}
	return o
}

// datastoreOptsFromConfig forwards every database setting of the service
// configuration that the pools honour, and options passed to WithDatastore
// override the configuration.
func TestDatastoreOptsFromConfig(t *testing.T) {
	cfg := config.ConfigurationDefault{
		DatabasePrimaryURL:                   []string{"postgres://primary/db"},
		DatabaseReplicaURL:                   []string{"postgres://replica/db"},
		DatabaseSkipDefaultTransaction:       false,
		DatabaseMaxOpenConnections:           7,
		DatabaseMaxConnectionLifeTimeSeconds: 42,
	}

	t.Run("configuration", func(t *testing.T) {
		svc := &Service{configuration: &cfg}
		opts, _ := datastoreOptsFromConfig(svc, nil)
		o := applyPoolOptions(append([]pool.Option{
			pool.WithSkipDefaultTransaction(true), pool.WithPreferSimpleProtocol(true),
		}, opts...))
		require.False(t, o.SkipDefaultTransaction, "SKIP_DEFAULT_TRANSACTION")
		require.False(t, o.PreferSimpleProtocol, "PREFER_SIMPLE_PROTOCOL")
		require.Equal(t, 7, o.MaxOpen)
		require.Equal(t, 42*time.Second, o.MaxLifetime)
		require.Same(t, &cfg, o.TraceConfig)
		require.Equal(t, []pool.Connection{
			{DSN: "postgres://primary/db"}, {DSN: "postgres://replica/db", ReadOnly: true},
		}, o.Connections)
	})

	t.Run("explicit options win", func(t *testing.T) {
		svc := &Service{configuration: &cfg}
		opts, _ := datastoreOptsFromConfig(svc, []pool.Option{
			pool.WithSkipDefaultTransaction(true),
			pool.WithPreferSimpleProtocol(true),
			pool.WithMaxOpen(50),
			pool.WithMaxLifetime(time.Minute),
			pool.WithTraceConfig(slowTrace{}),
			pool.WithConnection("postgres://explicit/db", false),
		})
		o := applyPoolOptions(opts)
		require.True(t, o.SkipDefaultTransaction)
		require.True(t, o.PreferSimpleProtocol)
		require.Equal(t, 50, o.MaxOpen)
		require.Equal(t, time.Minute, o.MaxLifetime)
		require.Equal(t, slowTrace{}, o.TraceConfig)
		require.Len(t, o.Connections, 3, "connections are additive")
	})

	t.Run("skip default transaction true", func(t *testing.T) {
		c := cfg
		c.DatabaseSkipDefaultTransaction = true
		opts, _ := datastoreOptsFromConfig(&Service{configuration: &c}, nil)
		o := applyPoolOptions(append([]pool.Option{pool.WithSkipDefaultTransaction(false)}, opts...))
		require.True(t, o.SkipDefaultTransaction)
	})

	t.Run("unset sizes keep pool defaults", func(t *testing.T) {
		c := cfg
		c.DatabaseMaxOpenConnections, c.DatabaseMaxConnectionLifeTimeSeconds = 0, 0
		opts, _ := datastoreOptsFromConfig(&Service{configuration: &c}, nil)
		o := applyPoolOptions(append([]pool.Option{pool.WithMaxOpen(3), pool.WithMaxLifetime(time.Second)}, opts...))
		require.Equal(t, 3, o.MaxOpen)
		require.Equal(t, time.Second, o.MaxLifetime)
	})

	t.Run("no database configuration", func(t *testing.T) {
		opts, migrate := datastoreOptsFromConfig(
			&Service{configuration: struct{}{}}, []pool.Option{pool.WithMaxOpen(9)})
		require.False(t, migrate)
		require.Equal(t, 9, applyPoolOptions(opts).MaxOpen)
	})
}
