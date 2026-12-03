package main

import (
	"cloud.google.com/go/asset/apiv1/assetpb"
	"google.golang.org/protobuf/proto"
)

// searchTagger fills a resource search result's tags (#2361): tags,
// tagKeys, tagValues and tagValueIds are the resource's own bindings,
// effectiveTags its own and those it inherits, grouped by the resource
// each is attached to, nearest first, a nearer value of a key replacing
// a farther one (Resource Manager's tag inheritance). The search's
// tagKeys, tagValues, tagValueIds and effectiveTag* query fields match
// them. With no tag bound anywhere it is a no-op, so a search pays for
// tags only where some exist.
func (a iamAnalysis) searchTagger() func(*assetpb.ResourceSearchResult) {
	reg := a.registry()
	if reg == nil {
		return func(*assetpb.ResourceSearchResult) {}
	}
	if bs, err := reg.TagBindingsUnder("//"); err != nil || len(bs) == 0 {
		return func(*assetpb.ResourceSearchResult) {}
	}
	return func(res *assetpb.ResourceSearchResult) {
		at, err := reg.EffectiveTagsAttached(res.GetName())
		if err != nil || len(at) == 0 {
			return
		}
		var groups []*assetpb.EffectiveTagDetails
		byRes := map[string]*assetpb.EffectiveTagDetails{}
		for _, t := range at {
			et := t.Tag
			tag := &assetpb.Tag{TagKey: proto.String(et.GetNamespacedTagKey()), TagKeyId: proto.String(et.GetTagKey()),
				TagValue: proto.String(et.GetNamespacedTagValue())}
			if et.GetTagValue() != "" {
				tag.TagValueId = proto.String(et.GetTagValue())
			}
			if !et.GetInherited() {
				res.Tags = append(res.Tags, tag)
				res.TagKeys = append(res.TagKeys, et.GetNamespacedTagKey())
				res.TagValues = append(res.TagValues, et.GetNamespacedTagValue())
				if et.GetTagValue() != "" {
					res.TagValueIds = append(res.TagValueIds, et.GetTagValue())
				}
			}
			g := byRes[t.Attached]
			if g == nil {
				g = &assetpb.EffectiveTagDetails{AttachedResource: proto.String(t.Attached)}
				byRes[t.Attached] = g
				groups = append(groups, g)
			}
			g.EffectiveTags = append(g.EffectiveTags, proto.Clone(tag).(*assetpb.Tag))
		}
		res.EffectiveTags = groups
	}
}
