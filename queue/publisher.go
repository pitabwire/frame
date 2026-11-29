package queue

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"gocloud.dev/pubsub"
	"golang.org/x/oauth2"

	"github.com/pitabwire/frame/v3/data"
	"github.com/pitabwire/frame/v3/internal"
	"github.com/pitabwire/frame/v3/localization"
	"github.com/pitabwire/frame/v3/security"
)

const responseDrainLimit = 1 << defaultMaxBodyMiB

// errPublisherNotInitialized is returned by Publish before Init and after Stop.
var errPublisherNotInitialized = errors.New("publisher is not initialized")

type publisher struct {
	reference string
	url       string

	// lifecycleMu serialises Init and Stop. Publish and As never take it:
	// they read the atomics below, so an in-flight Publish racing Stop sees
	// either the live topic or nil, never a torn write.
	lifecycleMu sync.Mutex
	kind        atomic.Int64 // PublishKind
	topic       atomic.Pointer[pubsub.Topic]
	isInit      atomic.Bool

	httpClient  *http.Client
	tokenSource oauth2.TokenSource
	serviceName string

	// openTopic opens gocloud topics; tests override it. nil means pubsub.OpenTopic.
	openTopic func(ctx context.Context, url string) (*pubsub.Topic, error)

	ceConfig atomic.Pointer[cloudEventsPublishConfig]
	ctTarget atomic.Pointer[CloudTasksTarget]
}

func newPublisher(reference string, queueURL string) *publisher {
	return &publisher{
		reference: reference,
		url:       queueURL,
	}
}

func (p *publisher) Ref() string {
	return p.reference
}

func (p *publisher) Publish(ctx context.Context, payload any, headers ...map[string]string) error {
	metadata := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, metadata)

	for _, h := range headers {
		maps.Copy(metadata, h)
	}

	authClaim := security.ClaimsFromContext(ctx)
	if authClaim != nil {
		maps.Copy(metadata, authClaim.AsMetadata())
	}

	language := localization.FromContext(ctx)
	if len(language) > 0 {
		metadata = localization.ToMap(metadata, language)
	}

	message, err := internal.Marshal(payload)
	if err != nil {
		return err
	}

	switch kind := PublishKind(p.kind.Load()); kind {
	case PublishKindGoCloud:
		return p.publishGoCloud(ctx, message, metadata)
	case PublishKindCloudEventsHTTP:
		return p.publishCloudEvents(ctx, message, metadata)
	case PublishKindCloudTasks:
		return p.publishCloudTasks(ctx, message, metadata)
	default:
		return fmt.Errorf("queue: unknown publish kind %v", kind)
	}
}

func (p *publisher) publishGoCloud(ctx context.Context, message []byte, metadata map[string]string) error {
	topic := p.topic.Load()
	if topic == nil {
		return errPublisherNotInitialized
	}
	return topic.Send(ctx, &pubsub.Message{
		Body:     message,
		Metadata: metadata,
	})
}

func (p *publisher) Init(ctx context.Context) error {
	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()

	if p.alreadyInit() {
		return nil
	}

	kind, err := ClassifyPublisherURL(p.url)
	if err != nil {
		return err
	}
	p.kind.Store(int64(kind))

	if initErr := p.initByKind(ctx, kind); initErr != nil {
		// Drivers echo the full URL (credentials included) in their errors.
		return data.DSN(p.url).ScrubError(initErr)
	}

	p.isInit.Store(true)
	return nil
}

func (p *publisher) alreadyInit() bool {
	if !p.isInit.Load() {
		return false
	}
	if PublishKind(p.kind.Load()) == PublishKindGoCloud {
		return p.topic.Load() != nil
	}
	return true
}

func (p *publisher) initByKind(ctx context.Context, kind PublishKind) error {
	switch kind {
	case PublishKindGoCloud:
		open := p.openTopic
		if open == nil {
			open = pubsub.OpenTopic
		}
		topic, err := open(ctx, p.url)
		if err != nil {
			return err
		}
		p.topic.Store(topic)
		return nil
	case PublishKindCloudEventsHTTP:
		return p.initCloudEvents()
	case PublishKindCloudTasks:
		return p.initCloudTasks()
	default:
		return fmt.Errorf("queue: unknown publish kind %v", kind)
	}
}

func (p *publisher) initCloudEvents() error {
	cfg, err := parseCloudEventsPublishConfig(p.url, p.reference, p.serviceName)
	if err != nil {
		return err
	}
	if p.httpClient == nil {
		return fmt.Errorf("publisher %s: cloudevents: HTTP client not configured", p.reference)
	}
	p.ceConfig.Store(cfg)
	return nil
}

func (p *publisher) initCloudTasks() error {
	target, err := ParseCloudTasksURL(p.url)
	if err != nil {
		return err
	}
	if p.tokenSource == nil {
		return fmt.Errorf("publisher %s: cloudtasks: no credentials configured", p.reference)
	}
	if p.httpClient == nil {
		return fmt.Errorf("publisher %s: cloudtasks: HTTP client not configured", p.reference)
	}
	p.ctTarget.Store(target)
	return nil
}

func (p *publisher) Initiated() bool {
	return p.isInit.Load()
}

const defaultPublisherShutdownTimeoutSeconds = 30

func (p *publisher) Stop(ctx context.Context) error {
	var sctx context.Context
	var cancelFunc context.CancelFunc

	select {
	case <-ctx.Done():
		sctx = context.Background()
	default:
		sctx = ctx
	}

	sctx, cancelFunc = context.WithTimeout(sctx, time.Second*defaultPublisherShutdownTimeoutSeconds)
	defer cancelFunc()

	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()

	p.isInit.Store(false)
	p.ceConfig.Store(nil)
	p.ctTarget.Store(nil)

	// Swap detaches the topic atomically, so concurrent Stop calls shut it
	// down exactly once and in-flight Publish calls holding the old pointer
	// get gocloud's clean "topic has been Shutdown" error.
	topic := p.topic.Swap(nil)
	if topic == nil {
		return nil
	}

	// mem:// topics are shared process-wide by the gocloud URL opener;
	// shutting one down would break every other publisher/subscriber on it.
	if strings.HasPrefix(strings.ToLower(p.url), "mem://") {
		return nil
	}

	if err := topic.Shutdown(sctx); err != nil && !isTopicAlreadyShutdownErr(err) {
		return err
	}
	return nil
}

func (p *publisher) As(i any) bool {
	topic := p.topic.Load()
	if topic == nil {
		return false
	}
	return topic.As(i)
}

func isTopicAlreadyShutdownErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "topic has been shutdown")
}

func drainAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, responseDrainLimit))
	_ = resp.Body.Close()
}
