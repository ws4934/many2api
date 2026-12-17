package muse

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image/png"
	"io"
	"strings"
	"testing"
	"time"
)

// Browser-only fixtures: no login, network request to Muse or generated media.
func TestLiveComposerScopesUploads(t *testing.T) {
	p := blankPage(t, liveEngine(t))
	ctx := context.Background()
	eval := func(expr string) {
		t.Helper()
		if err := p.cmd(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "awaitPromise": true}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprint("form=", legacy), func(t *testing.T) {
			tag := "section"
			if legacy {
				tag = "form"
			}
			html := `<main><div class="hatch-chat-groupable-bubble chat-user-bubble"><button id="history-remove" aria-label="Remove attachment"></button><input id="history-file" type="file"><div role="status"><img></div></div><` + tag + ` id="composer"><div id="previews"></div><div><textarea></textarea><button aria-label="Send">Send</button><input id="upload" type="file" multiple></div></` + tag + `></main>`
			eval(`document.body.innerHTML=` + mustJSON(html) + `;window.historyClicks=0;document.querySelector('#history-remove').onclick=()=>window.historyClicks++;
document.querySelector('#upload').onchange=()=>{document.querySelector('#previews').innerHTML='';for(const f of document.querySelector('#upload').files){const b=document.createElement('button');b.setAttribute('aria-label','Remove attachment');b.onclick=()=>b.remove();document.querySelector('#previews').append(b);}};`)
			var count int
			if err := p.js(ctx, "attachmentCount", &count); err != nil || count != 0 {
				t.Fatalf("history counted: %d %v", count, err)
			}
			files := []attachment{
				{Name: "image.png", MIME: "image/png", Data: []byte("image-fixture")},
				{Name: "reference.mp4", MIME: "video/mp4", Data: referenceMP4(6000, "isom")},
				{Name: "voice.wav", MIME: "audio/wav", Data: referenceWAV()},
				{Name: "report.docx", MIME: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", Data: referenceDOCX(t)},
			}
			if err := p.attach(ctx, files); err != nil {
				t.Fatal(err)
			}
			if err := p.js(ctx, "attachmentCount", &count); err != nil || count != len(files) {
				t.Fatalf("uploaded count=%d %v", count, err)
			}
			// Read actual File bytes from the selected control, not only its count.
			var actual struct {
				Result struct {
					Value []string `json:"value"`
				} `json:"result"`
			}
			if err := p.cmd(ctx, "Runtime.evaluate", map[string]any{"expression": `Promise.all([...document.querySelector('#upload').files].map(async f=>btoa(String.fromCharCode(...new Uint8Array(await f.arrayBuffer())))))`, "awaitPromise": true, "returnByValue": true}, &actual); err != nil {
				t.Fatal(err)
			}
			if len(actual.Result.Value) != len(files) {
				t.Fatalf("file bytes=%v", actual.Result.Value)
			}
			for i, file := range files {
				if actual.Result.Value[i] != base64.StdEncoding.EncodeToString(file.Data) {
					t.Fatalf("file %s changed in upload", file.Name)
				}
			}
			eval(`document.querySelector('#previews').insertAdjacentHTML('beforeend','<div id="busy" role="status"><video></video></div>')`)
			if err := p.js(ctx, "attachmentCount", &count); err != nil || count != -1 {
				t.Fatalf("processing count=%d %v", count, err)
			}
			eval(`document.querySelector('#busy').remove()`)
			if err := p.attach(ctx, nil); err != nil {
				t.Fatal(err)
			}
			var untouched struct {
				Result struct {
					Value bool `json:"value"`
				} `json:"result"`
			}
			if err := p.cmd(ctx, "Runtime.evaluate", map[string]any{"expression": `window.historyClicks===0 && document.querySelector('#history-file').files.length===0 && document.querySelector('#previews').children.length===0`, "returnByValue": true}, &untouched); err != nil || !untouched.Result.Value {
				t.Fatalf("history changed or attachments retained: %+v %v", untouched, err)
			}
		})
	}
}

func TestLiveVideoAttachmentAfterReadyText(t *testing.T) {
	p := blankPage(t, liveEngine(t))
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	expr := `document.body.innerHTML='<div class="hatch-chat-groupable-bubble chat-user-bubble"><p>generate</p></div><div class="hatch-chat-groupable-bubble hatch-agent-bubble-bg"><p>Your video is ready.</p></div>';setTimeout(()=>{const a=document.createElement('div');a.dataset.testid='hatch-chat-attachment-presentation-video';const v=document.createElement('video');v.src=URL.createObjectURL(new Blob(['generated-video'],{type:'video/mp4'}));a.append(v);document.body.append(a);},30000);`
	if err := p.cmd(ctx, "Runtime.evaluate", map[string]any{"expression": expr}, nil); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	file, err := p.waitGeneratedMedia(ctx, mediaJob{Kind: mediaVideo}, nil, start)
	if err != nil || string(file.Data) != "generated-video" || !strings.HasPrefix(file.MIME, "video/") {
		t.Fatalf("late attachment=%q %s %v", file.Data, file.MIME, err)
	}
	t.Logf("delivered late video after %s", time.Since(start).Round(time.Millisecond))
}

func TestLiveComposerClicksOnlyItsSend(t *testing.T) {
	p := blankPage(t, liveEngine(t))
	ctx := context.Background()
	for _, tc := range []struct {
		attrs, text string
		click       bool
	}{
		{`aria-label="Send message"`, "", true}, {`data-testid="hatch-composer-send-button"`, "", true}, {"", "发送消息", true},
		{`aria-label="Send" aria-disabled="true"`, "", false}, {`aria-label="Send" disabled`, "", false}, {`aria-label="Send" inert`, "", false}, {"", "Send feedback", false},
	} {
		html := `<aside><textarea></textarea><button aria-label="Send">Send</button></aside><main><section><div><div><div><div><textarea></textarea></div></div></div></div><div class="hatch-chat-groupable-bubble"><button aria-label="Send"></button></div><button id="real" class="bg-chat-user-bubble" ` + tc.attrs + `>` + tc.text + `</button></section></main>`
		setup := `document.body.innerHTML=` + mustJSON(html) + `;window.clicks=[];document.body.onclick=e=>window.clicks.push(e.target.id)`
		if err := p.cmd(ctx, "Runtime.evaluate", map[string]any{"expression": setup}, nil); err != nil {
			t.Fatal(err)
		}
		var ok bool
		if err := p.js(ctx, "setPrompt", &ok, "hello"); err != nil || !ok {
			t.Fatal("setPrompt", err)
		}
		if err := p.js(ctx, "clickSend", &ok); err != nil || ok != tc.click {
			t.Fatalf("click %v: %v %v", tc, ok, err)
		}
		var result struct{ Result struct{ Value bool } }
		expr := fmt.Sprintf(`document.querySelector("main textarea").value==="hello" && JSON.stringify(window.clicks)===JSON.stringify(%s)`, map[bool]string{true: `["real"]`, false: "[]"}[tc.click])
		if err := p.cmd(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true}, &result); err != nil || !result.Result.Value {
			t.Fatalf("wrong composer/control: %v", tc)
		}
	}
}

// A preview and the original have separate URLs; a pre-existing dialog and
// an unrelated image must not win even though both are larger.
func TestLiveGeneratedImageViewer(t *testing.T) {
	p := blankPage(t, liveEngine(t))
	for _, tc := range []struct {
		name                                                            string
		width, height, viewerWidth, viewerHeight, wantWidth, wantHeight int
		button                                                          bool
	}{
		{"preview", 498, 664, 1344, 1792, 1344, 1792, true},
		{"already large", 1200, 1600, 1500, 2000, 1200, 1600, true},
		{"no button", 498, 664, 0, 0, 498, 664, false},
		{"same size", 498, 664, 498, 664, 498, 664, true},
		{"unrelated shape", 498, 664, 1600, 900, 498, 664, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			setup := fmt.Sprintf(`(async()=>{
				const pic=(w,h)=>{const c=document.createElement('canvas');c.width=w;c.height=h;return c.toDataURL()};
				document.body.innerHTML='<div role="dialog"><img id="old"></div><div class="hatch-chat-groupable-bubble chat-user-bubble">draw</div><div data-testid="hatch-chat-attachment-presentation-image"><button><img id="preview"></button></div>';
				window.clicks=0;
				document.querySelector('#old').src=pic(1500,2000);
				const img=document.querySelector('#preview'),btn=img.parentElement;
				img.src=pic(%d,%d);await img.decode();
				if(!%t) {btn.replaceWith(img);return}
				btn.onclick=()=>{window.clicks++;setTimeout(()=>{
					const viewer=document.createElement('div');viewer.setAttribute('role','dialog');viewer.id='viewer';
					viewer.innerHTML='<img>';viewer.firstChild.src=pic(%d,%d);
					viewer.onkeydown=e=>{if(e.key==='Escape')viewer.remove()};document.body.append(viewer)
				},100)}
			})()`, tc.width, tc.height, tc.button, tc.viewerWidth, tc.viewerHeight)
			if err := p.cmd(ctx, "Runtime.evaluate", map[string]any{"expression": setup, "awaitPromise": true}, nil); err != nil {
				t.Fatal(err)
			}
			file, err := p.waitGeneratedMedia(ctx, mediaJob{Kind: mediaImage}, nil, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := png.DecodeConfig(bytes.NewReader(file.Data))
			if err != nil || cfg.Width != tc.wantWidth || cfg.Height != tc.wantHeight || file.Width != cfg.Width || file.Height != cfg.Height {
				t.Fatalf("result=%dx%d bytes=%dx%d err=%v", file.Width, file.Height, cfg.Width, cfg.Height, err)
			}
			var result struct{ Result struct{ Value bool } }
			expr := fmt.Sprintf(`window.clicks===%d && !document.querySelector('#viewer') && !!document.querySelector('#old')`, map[bool]int{true: 1, false: 0}[tc.button && tc.width < 1000])
			if err := p.cmd(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true}, &result); err != nil || !result.Result.Value {
				t.Fatalf("viewer lifecycle: %v", err)
			}
		})
	}
}

func TestLiveComposerDelayedAndMissingReferences(t *testing.T) {
	p := blankPage(t, liveEngine(t))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	eval := func(expr string) {
		t.Helper()
		if err := p.cmd(ctx, "Runtime.evaluate", map[string]any{"expression": expr}, nil); err != nil {
			t.Fatal(err)
		}
	}
	eval(`document.body.innerHTML='<section><textarea></textarea><input type=file multiple><button aria-label="Send" onclick="window.sent=true"></button></section>';
		window.sent=false;window.addRef=()=>document.querySelector("section").insertAdjacentHTML("beforeend",'<button aria-label="Remove attachment"></button>');
		document.querySelector("input").onchange=()=>{addRef();setTimeout(addRef,450)}`)
	if err := p.attach(ctx, []attachment{{Data: []byte("first")}, {Data: []byte("second")}}); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		var clicked bool
		if err := p.js(ctx, "clickSend", &clicked, 2); err != nil || clicked != want {
			t.Fatalf("clicked=%v want=%v err=%v", clicked, want, err)
		}
	}
	eval(`document.querySelector('button[aria-label="Remove attachment"]').remove()`)
	check(false)
	eval(`addRef();addRef()`)
	check(false)
	eval(`document.querySelector('button[aria-label="Remove attachment"]').remove()`)
	check(true)
}

func TestLiveComposerSendInterruptedAfterClick(t *testing.T) {
	p := blankPage(t, liveEngine(t))
	setup := `document.body.innerHTML='<section><textarea></textarea><button aria-label="Send" onclick="window.clicks++"></button></section>';window.clicks=0`
	if err := p.cmd(t.Context(), "Runtime.evaluate", map[string]any{"expression": setup}, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	notified := 0
	_, err := p.send(ctx, "animate", 0, func() { notified++; cancel() })
	if err == nil || notified != 1 {
		t.Fatalf("interrupted send: notified=%d err=%v", notified, err)
	}
	var counter struct{ Result struct{ Value int } }
	if err := p.cmd(t.Context(), "Runtime.evaluate", map[string]any{"expression": "window.clicks", "returnByValue": true}, &counter); err != nil || counter.Result.Value != 1 {
		t.Fatalf("sent %d times: %v", counter.Result.Value, err)
	}
}

// Muse now mounts a poster in chat and creates the video blob only while
// the result viewer is open. This fixture intentionally has no decodable
// frames: headless-shell cannot supply H.264 playback metadata.
func TestLiveLazyVideoViewer(t *testing.T) {
	p := blankPage(t, liveEngine(t))
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprint("resume=", resume), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			want := referenceMP4(6000, "isom")
			expr := fmt.Sprintf(`(()=>{
				const url=(base64)=>URL.createObjectURL(new Blob([Uint8Array.from(atob(base64),c=>c.charCodeAt(0))],{type:"application/octet-stream"}));
				const card=(id)=>'<div data-testid="hatch-chat-attachment-presentation-video"><button id="'+id+'" data-hatch-video-wrapper data-hatch-video-ready="false"><img src="data:image/png;base64,AA=="></button></div>';
				document.body.innerHTML='<div role="dialog" id="old"><video></video></div>'+card('history')+
					'<div class="hatch-chat-groupable-bubble chat-user-bubble">make a video'+card('upload')+'</div>'+
					'<div class="hatch-chat-groupable-bubble hatch-agent-bubble-bg"><p>视频已生成。</p>'+card('result')+'</div>'+
					'<aside>'+card('sidebar')+'</aside><button id="send" aria-label="Send">Send</button>';
				if (%t) document.getElementById("result").parentElement.dataset.testid="hatch-chat-attachment-presentation-file";
				window.clicks=[];
				document.body.onclick=e=>window.clicks.push(e.target.id);
				const stale=url(%q);
				document.getElementById('old').firstChild.src=stale;
				document.getElementById('result').onclick=()=>{
					const d=document.createElement("div");d.setAttribute("role","dialog");d.id="viewer";
					d.innerHTML='<button id="download">Download</button><video><source></video>';
					document.body.append(d);
					const video=d.querySelector("video");
					video.firstChild.src=stale;
					const fresh=url(%q);
					setTimeout(()=>{ video.firstChild.src=fresh; video.load() },250);
					d.onkeydown=e=>{if(e.key==='Escape'){URL.revokeObjectURL(fresh);d.remove()}};
				};
			})()`, resume, base64.StdEncoding.EncodeToString(referenceMP4(1000, "isom")), base64.StdEncoding.EncodeToString(want))
			if err := p.cmd(ctx, "Runtime.evaluate", map[string]any{"expression": expr}, nil); err != nil {
				t.Fatal(err)
			}
			var progress []int
			job := mediaJob{Kind: mediaVideo, OnProgress: func(v int) { progress = append(progress, v) }}
			var file mediaFile
			var err error
			if resume {
				job.Thread = "/thread/00000000-0000-0000-0000-000000000001"
				store, _ := videoArchive(t)
				job.storeVideo = streamVideo(store, "", job)
				file, err = p.generateTurn(ctx, job)
				if err != nil || file.seconds != 6 || len(file.Data) != 0 {
					t.Fatalf("streamed viewer: seconds=%d bytes=%d err=%v", file.seconds, len(file.Data), err)
				}
				_, body, openErr := store.OpenVideo(ctx, file.assetID)
				if openErr != nil {
					t.Fatal(openErr)
				}
				defer body.Close()
				file.Data, err = io.ReadAll(body)
			} else {
				file, err = p.waitGeneratedMedia(ctx, job, nil, time.Now())
			}
			if err != nil || !bytes.Equal(file.Data, want) || file.MIME != "video/mp4" {
				t.Fatalf("video bytes=%d type=%q progress=%v err=%v", len(file.Data), file.MIME, progress, err)
			}
			var result struct{ Result struct{ Value bool } }
			check := `JSON.stringify(window.clicks)==='["result"]' && !!document.getElementById('old') && !document.getElementById('viewer')`
			if err := p.cmd(ctx, "Runtime.evaluate", map[string]any{"expression": check, "returnByValue": true}, &result); err != nil || !result.Result.Value {
				t.Fatalf("unexpected click or viewer leaked: %v", err)
			}
		})
	}
}
