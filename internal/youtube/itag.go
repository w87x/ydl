package youtube

// itagTable maps the itag numbers YouTube has used for a decade to what
// they mean in container, height and fps. The server sends only the itag
// and a mimeType; the semantics of the number live here. The table is
// mirrored from yt-dlp, which mirrored it from years of reverse
// engineering — it is public knowledge, not a secret.

type itagInfo struct {
	Ext    string
	Height int
	FPS    int
	Audio  bool // audio-only rendition
}

var itagTable = map[int]itagInfo{
	// muxed audio+video
	17: {Ext: "3gp", Height: 144},
	18: {Ext: "mp4", Height: 360},
	22: {Ext: "mp4", Height: 720},

	// video only, mp4 (H.264)
	160: {Ext: "mp4", Height: 144},
	133: {Ext: "mp4", Height: 240},
	134: {Ext: "mp4", Height: 360},
	135: {Ext: "mp4", Height: 480},
	136: {Ext: "mp4", Height: 720},
	137: {Ext: "mp4", Height: 1080},
	138: {Ext: "mp4", Height: 2160},
	298: {Ext: "mp4", Height: 720, FPS: 60},
	299: {Ext: "mp4", Height: 1080, FPS: 60},

	// video only, webm (VP9)
	242: {Ext: "webm", Height: 240},
	243: {Ext: "webm", Height: 360},
	244: {Ext: "webm", Height: 480},
	247: {Ext: "webm", Height: 720},
	248: {Ext: "webm", Height: 1080},
	271: {Ext: "webm", Height: 1440},
	313: {Ext: "webm", Height: 2160},

	// audio only
	139: {Ext: "m4a", Audio: true},
	140: {Ext: "m4a", Audio: true},
	141: {Ext: "m4a", Audio: true},
	171: {Ext: "webm", Audio: true},
	249: {Ext: "webm", Audio: true},
	250: {Ext: "webm", Audio: true},
	251: {Ext: "webm", Audio: true},
}
