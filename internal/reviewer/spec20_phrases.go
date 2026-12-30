package reviewer

const (
	promptContextComplete       = "\u4e0a\u4e0b\u6587\u5df2\u5b8c\u6574\uff0c\u4e0d\u8981\u8c03\u7528\u5de5\u5177\uff0c\u76f4\u63a5\u8f93\u51fa\u5b8c\u6574 Markdown \u8bc4\u5ba1\u3002"
	promptContextIncomplete     = "\u4e0a\u4e0b\u6587\u4e0d\u5b8c\u6574\u3002\u4ec5\u9488\u5bf9 `<cr_unexpanded>` \u5217\u51fa\u7684\u9879\u4f7f\u7528\u5de5\u5177\uff0c\u6700\u591a `2` \u8f6e\u5e76\u884c\u8c03\u7528\uff0c\u7b2c `3` \u8f6e\u5fc5\u987b\u8f93\u51fa\u5b8c\u6574 Markdown \u8bc4\u5ba1\u3002"
	promptSpecIncomplete        = "\u4ec5\u5141\u8bb8\u8bfb\u53d6 `omitted_spec_docs` \u4e0e\u672a\u5185\u8054\u7684 `snapshot_patch_path` \u884c\u53f7\u533a\u95f4\uff1b\u5b8c\u6210\u540e\u76f4\u63a5\u8f93\u51fa\u5b8c\u6574 Markdown \u8bc4\u5ba1\u3002"
	promptSpecDocsOnly          = "\u6700\u591a `1` \u8f6e\u5e76\u884c `Read` \u4ec5\u8bfb\u53d6 `omitted_spec_docs` \u4e2d\u5217\u51fa\u7684\u672a\u5185\u8054\u89c4\u683c\u6587\u6863\uff1b\u5b8c\u6210\u540e\u76f4\u63a5\u8f93\u51fa\u5b8c\u6574 Markdown \u8bc4\u5ba1\u3002"
	unverifiedMarker            = "\u672a\u5b8c\u6210\u6838\u67e5"
	unverifiedReportNote        = "> [\u672a\u5b8c\u6210\u6838\u67e5] \u672c\u8f6e\u89e6\u53ca\u8f6e\u6b21\u786c\u4e0a\u9650\uff0c\u4ee5\u4e0b\u8bc4\u5ba1\u57fa\u4e8e\u5df2\u63d0\u4f9b\u4e0a\u4e0b\u6587\u6536\u5c3e\uff0c\u672a\u5b8c\u6210\u5b8c\u6574\u5de5\u5177\u6838\u67e5\u3002\n\n"
	promptContextZeroToolLocked = "\u96f6\u5de5\u5177\u9501\u5b9a\uff08DisableTools=true\uff09\uff1a\u4ec5\u4f9d\u636e\u5df2\u63d0\u4f9b\u5206\u7247\u4e0a\u4e0b\u6587\u8f93\u51fa\u5b8c\u6574 Markdown \u8bc4\u5ba1\u3002"
	promptNegativeStopContract  = "- SINGLE-PASS FORWARD NEGATIVE-STOP CONTRACT (single-pass forward negative-stop): Perform one forward pass over the changed hunks and their inlined `R0`/`R1` context; if no concrete, triggerable counterexample is found on that pass, immediately output \"No issues found.\" Do NOT run speculative multi-round self-falsification against unchanged code.\n"
)
