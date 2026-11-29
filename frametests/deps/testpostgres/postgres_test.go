package testpostgres_test

import (
	"context"
	"net/url"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/frametests/deps/testpostgres"
	"github.com/pitabwire/frame/v3/frametests/rlstest"
)

// DefaultCredentialsSuite runs testpostgres.New(), whose default password
// contains '@', a character that must be escaped in a URL's userinfo.
type DefaultCredentialsSuite struct {
	frametests.FrameBaseTestSuite
}

func (s *DefaultCredentialsSuite) SetupSuite() {
	s.InitResourceFunc = func(_ context.Context) []definition.TestResource {
		return []definition.TestResource{testpostgres.New()}
	}
	s.FrameBaseTestSuite.SetupSuite()
}

func TestDefaultCredentialsSuite(t *testing.T) {
	suite.Run(t, new(DefaultCredentialsSuite))
}

func (s *DefaultCredentialsSuite) TestDSNsCarryEscapedCredentials() {
	ctx := s.T().Context()
	dep := s.Resources()[0]

	for name, dsn := range map[string]string{
		"external": dep.GetDS(ctx).String(),
		"internal": dep.GetInternalDS(ctx).String(),
	} {
		s.Run(name, func() {
			u, err := url.Parse(dsn)
			s.Require().NoError(err)
			s.Require().Equal(testpostgres.DBUser, u.User.Username())
			password, ok := u.User.Password()
			s.Require().True(ok)
			s.Require().Equal(testpostgres.DBPassword, password)
			s.Require().Equal("/"+testpostgres.DBName, u.Path)
		})
	}
}

// rlstest.CreateRole is the documented companion of testpostgres; it must
// accept the DSN testpostgres.New() hands out.
func (s *DefaultCredentialsSuite) TestRLSRoleCanBeCreatedWithDefaultDSN() {
	ctx := s.T().Context()
	s.Require().NoError(rlstest.CreateRole(ctx, s.Resources()[0].GetDS(ctx).String()))
}
