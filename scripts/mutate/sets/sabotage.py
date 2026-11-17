"""Саботажи: подмены, которые проверяют сами тесты — затрагивает ли Prepare
драйверы, проверяется ли каждый получатель недоверенного, держится ли guard
постоянного времени."""
MUTANTS = []
def add(id, pkg, edits, run=None):
    d = {'id': id, 'pkg': pkg, 'edits': edits}
    if run:
        d['run'] = run
    MUTANTS.append(d)
P='internal/push/'
add('S01-prepare-touches-store','push',[[P+'validate.go','	if len(req.Batch.GetRequests()) == 0 {\n		return nil, fmt.Errorf("%w: в батче нет ни одного запроса", ErrWrongRequestData)\n	}\n','	if len(req.Batch.GetRequests()) == 0 {\n		return nil, fmt.Errorf("%w: в батче нет ни одного запроса", ErrWrongRequestData)\n	}\n	_, _ = c.store.Commit(context.Background(), req.Tenant.ID, []Draft{{Message: &pb.OutgoingMessage{Body: "S01"}}})\n	_, _ = c.presence.Online(context.Background(), req.Tenant.ID, nil)\n']])
add('S02-untrusted-sig-first-only-push','push',[[P+'validate.go','		if req.Trust == Untrusted {\n			if item.GetIsPrivate() {','		if req.Trust == Untrusted && len(refs) == 0 {\n			if item.GetIsPrivate() {']])
add('S02-untrusted-sig-first-only-transport','transport',[[P+'validate.go','		if req.Trust == Untrusted {\n			if item.GetIsPrivate() {','		if req.Trust == Untrusted && len(refs) == 0 {\n			if item.GetIsPrivate() {']])
add('S03-guard-bypass-nonconstant-compare','channel',[['internal/channel/verify.go','	if hmac.Equal(v.digest(data), want) {\n		return true\n	}','	got := hex.EncodeToString(v.digest(data))\n	if got == hex.EncodeToString(want) {\n		return true\n	}']])
add('S06-publish-guard-bypass-array-compare','tenant',[['internal/tenant/publish.go','	return subtle.ConstantTimeCompare(got[:], want[:]) == 1','	return got == want'],['internal/tenant/publish.go','	"crypto/subtle"\n','']])
add('S07-publication-sig-nonconstant-compare','channel',[['internal/channel/schemes.go','	return hmac.Equal(v.digest(data), want)\n}','	return string(v.digest(data)) == string(want)\n}']])
add('S04-maxpayload-no-inheritance','push',[[P+'core.go','	if l.MaxPayload <= 0 {\n		l.MaxPayload = c.limits.MaxPayload\n	}\n','']])
add('S05-untrusted-private-stats-allowed','push',[[P+'validate.go','		case *pb.Request_ChannelStats:\n			refs, err := validateChannels(req, body.ChannelStats.GetChannels(), perList)','		case *pb.Request_ChannelStats:\n			r2 := req\n			r2.Trust = Trusted\n			refs, err := validateChannels(r2, body.ChannelStats.GetChannels(), perList)']])
add('S05-untrusted-private-stats-allowed-transport','transport',[[P+'validate.go','		case *pb.Request_ChannelStats:\n			refs, err := validateChannels(req, body.ChannelStats.GetChannels(), perList)','		case *pb.Request_ChannelStats:\n			r2 := req\n			r2.Trust = Trusted\n			refs, err := validateChannels(r2, body.ChannelStats.GetChannels(), perList)']])
