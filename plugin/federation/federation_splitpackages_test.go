//go:generate go run ../../testdata/gqlgen.go -config testdata/splitpackages/gqlgen.yml
package federation

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/99designs/gqlgen/client"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/99designs/gqlgen/plugin/federation/testdata/entityresolver"
	entityresolvergen "github.com/99designs/gqlgen/plugin/federation/testdata/entityresolver/generated"
	entityresolvermodel "github.com/99designs/gqlgen/plugin/federation/testdata/entityresolver/generated/model"
	"github.com/99designs/gqlgen/plugin/federation/testdata/splitpackages"
	splitgen "github.com/99designs/gqlgen/plugin/federation/testdata/splitpackages/generated"
	splitmodel "github.com/99designs/gqlgen/plugin/federation/testdata/splitpackages/generated/model"
)

func splitPackagesClient(entities splitgen.EntityResolver) *client.Client {
	var root splitgen.ResolverRoot = &splitpackages.Resolver{}
	if entities != nil {
		root = splitRoot{ResolverRoot: root, entities: entities}
	}
	srv := handler.New(splitgen.NewExecutableSchema(splitgen.Config{Resolvers: root}))
	srv.AddTransport(transport.POST{})
	// _service is refused while introspection is off.
	srv.Use(extension.Introspection{})
	return client.New(srv)
}

// Intent: federation works under exec.layout split-packages, the layout large
// schemas need.
func TestSplitPackagesFederation(t *testing.T) {
	c := splitPackagesClient(nil)

	t.Run("entities, including @requires fields", func(t *testing.T) {
		var resp struct {
			Entities []struct {
				ID, Name, Company, Title string
				Diameter, Mass           int
			} `json:"_entities"`
		}

		c.MustPost(
			entityQuery([]string{
				"Account {id name}",
				"Contact {name company title}",
				"Planet {name diameter mass}",
			}),
			&resp,
			client.Var("representations", []map[string]any{
				{"__typename": "Account", "id": "1"},
				{"__typename": "Contact", "name": "Ada", "company": "Engines", "title": "Countess"},
				{"__typename": "Planet", "name": "Mars", "diameter": 6779, "mass": 642},
			}),
		)

		require.Len(t, resp.Entities, 3)
		require.Equal(t, "1", resp.Entities[0].ID)
		require.Equal(t, "account 1", resp.Entities[0].Name)
		require.Equal(t, "Engines", resp.Entities[1].Company)
		require.Equal(t, "Countess", resp.Entities[1].Title)
		require.Equal(t, 6779, resp.Entities[2].Diameter)
		require.Equal(t, 642, resp.Entities[2].Mass)
	})

	// A null representation value reaches the entity as nil, as in the other layouts.
	t.Run("null @requires fields and compound key parts", func(t *testing.T) {
		var resp struct {
			Entities []struct {
				Sku, Name        string
				Region, Nickname *string
				Moons            *int
			} `json:"_entities"`
		}

		c.MustPost(
			entityQuery([]string{
				"Part {sku region}",
				"Crate {sku region}",
				"Contact {name nickname}",
				"Planet {name moons}",
			}),
			&resp,
			client.Var("representations", []map[string]any{
				{"__typename": "Part", "sku": "p1", "region": nil},
				{"__typename": "Crate", "sku": "c1", "region": nil},
				{
					"__typename": "Contact",
					"name":       "Ada",
					"company":    "Engines",
					"title":      "Countess",
					"nickname":   nil,
				},
				{
					"__typename": "Planet",
					"name":       "Mars",
					"diameter":   6779,
					"mass":       642,
					"moons":      nil,
				},
			}),
		)

		require.Len(t, resp.Entities, 4)
		require.Equal(t, "p1", resp.Entities[0].Sku)
		require.Nil(t, resp.Entities[0].Region)
		require.Equal(t, "c1", resp.Entities[1].Sku)
		require.Nil(t, resp.Entities[1].Region)
		require.Equal(t, "Ada", resp.Entities[2].Name)
		require.Nil(t, resp.Entities[2].Nickname)
		require.Equal(t, "Mars", resp.Entities[3].Name)
		require.Nil(t, resp.Entities[3].Moons)
	})

	t.Run("service SDL", func(t *testing.T) {
		var resp struct {
			Service struct{ SDL string } `json:"_service"`
		}
		c.MustPost(`{ _service { sdl } }`, &resp)
		require.Contains(t, resp.Service.SDL, `type Account implements Named @key(fields: "id")`)
	})

	// Without a registered handler the shard panics on a union or interface.
	t.Run("union and interface fields", func(t *testing.T) {
		var resp struct {
			Thing struct{ Label string }
			Named struct{ ID, Name string }
		}
		c.MustPost(
			`{ thing { ... on Contact { label } } named { name ... on Account { id } } }`,
			&resp,
		)
		require.Equal(t, "from a union", resp.Thing.Label)
		require.Equal(t, "7", resp.Named.ID)
		require.Equal(t, "from an interface", resp.Named.Name)
	})
}

// overlapProbe detects two entity lookups in progress at once: each lookup
// waits briefly for a partner on an unbuffered channel.
type overlapProbe struct {
	partner    chan struct{}
	lookups    atomic.Int32
	overlapped atomic.Bool
}

func (p *overlapProbe) lookup() {
	p.lookups.Add(1)
	select {
	case p.partner <- struct{}{}:
		p.overlapped.Store(true)
	case <-p.partner:
		p.overlapped.Store(true)
	case <-time.After(100 * time.Millisecond):
	}
}

type splitRoot struct {
	splitgen.ResolverRoot
	entities splitgen.EntityResolver
}

func (r splitRoot) Entity() splitgen.EntityResolver { return r.entities }

type splitEntities struct {
	splitgen.EntityResolver
	probe *overlapProbe
}

func (r splitEntities) FindAccountByID(
	ctx context.Context,
	id string,
) (*splitmodel.Account, error) {
	r.probe.lookup()
	return r.EntityResolver.FindAccountByID(ctx, id)
}

func (r splitEntities) FindManyContactByNames(
	ctx context.Context,
	reps []*splitmodel.ContactByNamesInput,
) ([]*splitmodel.Contact, error) {
	r.probe.lookup()
	return r.EntityResolver.FindManyContactByNames(ctx, reps)
}

type singleFileRoot struct {
	entityresolvergen.ResolverRoot
	entities entityresolvergen.EntityResolver
}

func (r singleFileRoot) Entity() entityresolvergen.EntityResolver { return r.entities }

type singleFileEntities struct {
	entityresolvergen.EntityResolver
	probe *overlapProbe
}

func (r singleFileEntities) FindHelloByName(
	ctx context.Context,
	name string,
) (*entityresolvermodel.Hello, error) {
	r.probe.lookup()
	return r.EntityResolver.FindHelloByName(ctx, name)
}

func (r singleFileEntities) FindWorldNameByName(
	ctx context.Context,
	name string,
) (*entityresolvermodel.WorldName, error) {
	r.probe.lookup()
	return r.EntityResolver.FindWorldNameByName(ctx, name)
}

// Intent: entity lookups share the request's transaction, and one database
// connection cannot run two queries at once, so they must never overlap.
func TestEntityLookupsNeverOverlap(t *testing.T) {
	check := func(t *testing.T, c *client.Client, probe *overlapProbe, representations []map[string]any, lookups int32) {
		var resp struct {
			Entities []struct {
				Typename string `json:"__typename"`
			} `json:"_entities"`
		}
		c.MustPost(
			`query($representations: [_Any!]!) { _entities(representations: $representations) { __typename } }`,
			&resp,
			client.Var("representations", representations),
		)
		require.Len(t, resp.Entities, len(representations))
		require.Equal(t, lookups, probe.lookups.Load())
		require.False(t, probe.overlapped.Load(), "two entity lookups were in progress at once")
	}

	t.Run("split-packages", func(t *testing.T) {
		probe := &overlapProbe{partner: make(chan struct{})}
		base := &splitpackages.Resolver{}
		c := splitPackagesClient(splitEntities{EntityResolver: base.Entity(), probe: probe})
		check(t, c, probe, []map[string]any{
			{"__typename": "Account", "id": "1"},
			{"__typename": "Account", "id": "2"},
			{"__typename": "Contact", "name": "Ada", "company": "Engines", "title": "Countess"},
		}, 3)
	})

	t.Run("single-file", func(t *testing.T) {
		probe := &overlapProbe{partner: make(chan struct{})}
		base := &entityresolver.Resolver{}
		srv := handler.New(entityresolvergen.NewExecutableSchema(entityresolvergen.Config{
			Resolvers: singleFileRoot{
				ResolverRoot: base,
				entities:     singleFileEntities{EntityResolver: base.Entity(), probe: probe},
			},
		}))
		srv.AddTransport(transport.POST{})
		check(t, client.New(srv), probe, []map[string]any{
			{"__typename": "Hello", "name": "a"},
			{"__typename": "Hello", "name": "b"},
			{"__typename": "WorldName", "name": "c"},
		}, 3)
	})
}
