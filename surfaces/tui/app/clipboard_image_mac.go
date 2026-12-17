package tuiapp

import "context"

// Ask AppKit for explicit representations. In particular, never ask NSImage
// to load a URL. The optional named pasteboard keeps native tests isolated.
const macClipboardScript = `
ObjC.import('AppKit')
function run(argv) {
    const board = argv[1] ? $.NSPasteboard.pasteboardWithName(argv[1]) : $.NSPasteboard.generalPasteboard
    const revision = board.changeCount
    const types = ObjC.deepUnwrap(board.types) || []
    const stdout = $.NSFileHandle.fileHandleWithStandardOutput
    function send(kind, data) {
        if (board.changeCount !== revision) throw Error("Selection changed")
        stdout.writeData($(revision + "\n" + kind + "\n").dataUsingEncoding($.NSUTF8StringEncoding))
        if (data) stdout.writeData(data)
    }
    for (const type of ['public.png', 'public.jpeg', 'com.compuserve.gif', 'org.webmproject.webp', 'public.tiff', 'com.microsoft.bmp']) {
        if (types.indexOf(type) < 0) continue
        if (argv[0] === 'probe') return send('image')
        const data = board.dataForType(type)
        if (data.length) return send('image', data)
    }
    if (types.indexOf('public.file-url') >= 0 && Number(board.pasteboardItems.count) === 1) {
        return send('url', board.dataForType('public.file-url'))
    }
}
`

func macClipboardCommand(paste bool, board string) clipboardCommand {
	mode := "probe"
	if paste {
		mode = "paste"
	}
	return clipboardCommand{name: "osascript", args: []string{"-l", "JavaScript", "-e", macClipboardScript, mode, board},
		label: "macOS clipboard image reader", timeout: clipboardImageCommandTimeout, limit: clipboardMaxTransfer}
}

func readMacClipboardImage(ctx context.Context, paste bool, board string) (clipboardImage, error) {
	out, err := runClipboardOutputCommand(ctx, macClipboardCommand(paste, board))
	if err != nil {
		return clipboardImage{}, err
	}
	return parseClipboardOutput(out)
}
