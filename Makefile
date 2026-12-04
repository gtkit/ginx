.PHONY: tool fmt check tag push-tag release-patch release-minor gittag delcommit
#########################################
#### 标准发版 Makefile：release-patch / release-minor / push-tag / gittag / delcommit
#### 发布分两步：release-* 跑门禁并推 main + 打本地标签；确认远端 CI 通过后再 push-tag
########################################

LINT_TARGETS ?= ./...

# ---- 发版配置 ----
# 本文件是模板，刷新 harness 时会被整体覆盖：**不要在这里改配置值**。
# 各包自己的取值写进同目录的 Makefile.vars（入库，与团队共享），用 = 直接赋值即可——
# 它在下面这些 ?= 默认值之前加载，已定义的变量不会被默认值覆盖。
# 例：
#     # gosec：examples/ 里是示例连接串，不是真实凭据
#     GOSEC_EXCLUDE = G101
-include Makefile.vars

# BUMP               发版语义级别：patch（默认）/ minor
# RELEASE_REMOTE     发版推送的 remote 名
# COVERAGE_MIN       覆盖率下限（百分比整数），0 表示不检查。默认 0：发版流程不是发现
#                    覆盖率不足的合适时机，那时改代码为时已晚；要卡就设成具体数字
# REQUIRE_CHANGELOG  1 表示必须有可用的发布说明，否则拒绝发版。日常把变更写进
#                    ## [Unreleased]，发版时自动定版为 ## [新版本] - 今天并提取为标签说明。
#                    版本标题带不带 v 前缀都认，自动定版时跟随文件里已有条目的写法
# EXTRA_TEST_TARGET  发版前额外执行的 make 目标名（如集成测试），留空则跳过
# GOSEC_EXCLUDE      gosec 跳过的规则号，逗号分隔，留空则不跳过任何规则。
#                    每条排除都要在上面的注释里写明理由（为什么这条在本包里不成立），
#                    没有书面理由的排除等于把安全检查关掉
BUMP              ?= patch
RELEASE_REMOTE    ?= gtkit
COVERAGE_MIN      ?= 0
REQUIRE_CHANGELOG ?= 1
EXTRA_TEST_TARGET ?=
GOSEC_EXCLUDE     ?=

define release_check_local
	root=$$(git rev-parse --show-toplevel); \
	branch=$$(git symbolic-ref --quiet HEAD || true); \
	if [ "$$root" != "$$(pwd -P)" ] || [ "$$branch" != "refs/heads/main" ]; then \
		echo "✗ 请在仓库根目录的 main 分支发版"; exit 1; \
	fi; \
	changes=$$(git status --porcelain=v1 --untracked-files=all); \
	if [ -n "$$changes" ]; then \
		printf '✗ 发版要求工作区干净\n%s\n' "$$changes"; exit 1; \
	fi; \
	candidate=$$(git rev-parse --verify HEAD);
endef

define release_check_remote
	remote_url=$$(git remote get-url --push --all "$(RELEASE_REMOTE)"); \
	if [ -z "$$remote_url" ] || [ "$$(printf '%s\n' "$$remote_url" | wc -l)" -ne 1 ]; then \
		echo "✗ 发版远端必须有唯一推送地址"; exit 1; \
	fi; \
	if ! main_ref=$$(GIT_TERMINAL_PROMPT=0 git ls-remote --exit-code "$$remote_url" refs/heads/main); then \
		echo "✗ 无法读取推送远端的 main"; exit 1; \
	fi; \
	remote_main=$$(printf '%s\n' "$$main_ref" | awk '$$2 == "refs/heads/main" { print $$1 }'); \
	if [ -z "$$remote_main" ]; then \
		echo "✗ 无法确认推送远端的 main"; exit 1; \
	fi;
endef

tool: ## 只读静态检查（不修改代码，格式化用 make fmt）
	@ echo "▶️ golangci-lint run"
	golangci-lint run $(LINT_TARGETS)
	@ echo "▶️ go fix -diff（现代写法门禁）"
	go fix -diff $(LINT_TARGETS)
	@ unformatted=$$(gofumpt -l .); \
	if [ -n "$$unformatted" ]; then \
	  echo "✗ 以下文件未按 gofumpt 格式化（运行 make fmt 修复）:"; echo "$$unformatted"; exit 1; \
	fi
	@ echo "✅ golangci-lint run"

fmt: ## 按 gofumpt 格式化代码（唯一允许写文件的格式化入口）
	gofumpt -l -w .

## govulncheck 检查漏洞 go install golang.org/x/vuln/cmd/govulncheck@latest
check:
	govulncheck ./...
	gosec $(if $(GOSEC_EXCLUDE),-exclude=$(GOSEC_EXCLUDE)) ./...
tag:
	@set -e; \
	$(release_check_local) \
	base=$$candidate; \
	$(release_check_remote) \
	checked_url=$$remote_url; \
	if ! git merge-base --is-ancestor "$$remote_main" "$$base"; then \
		echo "✗ 候选提交无法快进推送到远端 main，请先同步分支"; exit 1; \
	fi; \
	printf '▶️ 候选 %s → %s/main\n' "$$base" "$(RELEASE_REMOTE)"; \
	last=$$(git describe --tags --abbrev=0 "$$base" 2>/dev/null || true); \
	if [ -n "$$last" ]; then \
		echo "▶️ 空白检查 (git diff --check $$last..$$base)"; \
		git diff --check "$$last..$$base"; \
	fi; \
	echo "▶️ go mod tidy -diff"; go mod tidy -diff; \
	echo "▶️ go vet"; go vet ./...; \
	echo "▶️ go fix -diff（现代写法门禁）"; go fix -diff $(LINT_TARGETS); \
	echo "▶️ golangci-lint run"; golangci-lint run $(LINT_TARGETS); \
	echo "▶️ gofumpt 只读检查"; \
	unformatted=$$(gofumpt -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "✗ 以下文件未按 gofumpt 格式化（运行 make fmt 修复）:"; echo "$$unformatted"; exit 1; \
	fi; \
	echo "▶️ 测试 (race)"; go test -race -count=1 -timeout=5m ./...; \
	if [ -n "$(EXTRA_TEST_TARGET)" ]; then \
		echo "▶️ 额外测试（$(EXTRA_TEST_TARGET)）"; $(MAKE) $(EXTRA_TEST_TARGET); \
	fi; \
	if [ "$(COVERAGE_MIN)" -gt 0 ] 2>/dev/null; then \
		echo "▶️ 覆盖率 ≥ $(COVERAGE_MIN)%"; \
		go test -coverprofile=coverage.out ./... >/dev/null; \
		cov=$$(go tool cover -func=coverage.out | awk '/^total:/ {gsub(/%/,"",$$3); print $$3}'); \
		rm -f coverage.out; \
		awk -v c="$$cov" -v m="$(COVERAGE_MIN)" 'BEGIN { if (c+0 < m+0) { printf "✗ 覆盖率 %.1f%% < %s%%\n", c+0, m; exit 1 } printf "✓ 覆盖率 %.1f%%\n", c+0 }'; \
	fi; \
	echo "▶️ benchmark"; go test -bench=. -benchmem -count=3 -run='^$$' ./... >/dev/null; \
	echo "▶️ govulncheck"; govulncheck ./...; \
	echo "▶️ gosec"; gosec -quiet $(if $(GOSEC_EXCLUDE),-exclude=$(GOSEC_EXCLUDE)) ./...; \
	$(release_check_local) \
	if [ "$$candidate" != "$$base" ]; then \
		echo "✗ 检查期间候选提交已变化"; exit 1; \
	fi; \
	$(release_check_remote) \
	if [ "$$remote_url" != "$$checked_url" ] || ! git merge-base --is-ancestor "$$remote_main" "$$base"; then \
		echo "✗ 检查期间推送地址或远端 main 已变化，请先核对目标"; exit 1; \
	fi; \
	current=$$(grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+' version.go | head -n1 | tr -d 'v'); \
	if [ -z "$$current" ]; then echo "✗ version.go 中未找到版本号"; exit 1; fi; \
	maj=$$(echo $$current | cut -d. -f1); \
	min=$$(echo $$current | cut -d. -f2); \
	patch=$$(echo $$current | cut -d. -f3); \
	case "$(BUMP)" in \
	  patch) new="v$$maj.$$min.$$((patch+1))" ;; \
	  minor) new="v$$maj.$$((min+1)).0" ;; \
	  major) echo "✗ 本脚本不处理 MAJOR：只 bump tag 而不改 module path 是错误发布。破坏性变更留在当前 major 线以 MINOR 发布（make release-minor），并在 CHANGELOG 用 ⚠ 标注迁移说明"; exit 1 ;; \
	  *) echo "✗ BUMP 必须为 patch 或 minor（当前: $(BUMP)）"; exit 1 ;; \
	esac; \
	published=$$(GIT_TERMINAL_PROMPT=0 git ls-remote --tags "$$remote_url" "refs/tags/$$new"); \
	if [ -n "$$published" ] || git show-ref --verify --quiet "refs/tags/$$new"; then \
		printf '✗ 发版标签 %s 已存在\n' "$$new"; exit 1; \
	fi; \
	notes=""; changelog_bumped=0; today=$$(date +%Y-%m-%d); plain=$$(echo "$$new" | tr -d 'v'); \
	if grep -qE "^## \[v?$$plain\] - [0-9]{4}-[0-9]{2}-[0-9]{2}" CHANGELOG.md 2>/dev/null; then \
		notes=$$(awk -v h1="## [$$new] -" -v h2="## [$$plain] -" 'index($$0, h1) == 1 || index($$0, h2) == 1 { f = 1; next } f && /^## / { exit } f && /^### / { next } f { print }' CHANGELOG.md | sed -e '/./,$$!d'); \
	else \
		unreleased=$$(awk '/^## \[Unreleased\]/ { f = 1; next } f && /^## / { exit } f && /^### / { next } f { print }' CHANGELOG.md 2>/dev/null | sed -e '/./,$$!d'); \
		if [ -n "$$unreleased" ]; then \
			if grep -qE "^## \[v[0-9]" CHANGELOG.md; then head_ver="$$new"; else head_ver="$$plain"; fi; \
			awk -v line="## [$$head_ver] - $$today" '{ print } !d && /^## \[Unreleased\]/ { print ""; print line; d = 1 }' CHANGELOG.md > CHANGELOG.md.tmp && mv CHANGELOG.md.tmp CHANGELOG.md; \
			notes="$$unreleased"; changelog_bumped=1; \
			printf "▶️ CHANGELOG：[Unreleased] 已定版为 [%s] - %s\n" "$$head_ver" "$$today"; \
		elif [ "$(REQUIRE_CHANGELOG)" = "1" ]; then \
			echo "✗ 没有可用的发布说明：CHANGELOG.md 里既没有 ## [$$plain] - YYYY-MM-DD 条目，## [Unreleased] 下也没有内容"; \
			echo "  把本次变更写进 ## [Unreleased]，发版时会自动定版成 ## [$$plain] - $$today 并提取为标签说明"; exit 1; \
		fi; \
	fi; \
	printf "Bump (%s): v%s -> %s\n" "$(BUMP)" "$$current" "$$new"; \
	sed -E -i.bak 's/(const Version = ")([^"]+)(")/\1'"$$new"'\3/' version.go; \
	rm -f version.go.bak; \
	set -- version.go; \
	if [ "$$changelog_bumped" = "1" ]; then set -- "$$@" CHANGELOG.md; fi; \
	git commit --only -m "chore(release): 发布 $$new" -- "$$@"; \
	release_commit=$$(git rev-parse --verify HEAD); \
	if [ "$$(git rev-parse --verify "$$release_commit^")" != "$$base" ]; then \
		echo "✗ 版本提交的父提交与已检查候选不一致"; exit 1; \
	fi; \
	if [ -n "$$notes" ]; then \
		git tag -a -m "$$(printf '版本 %s\n\n主要变更：\n%s\n' "$$new" "$$notes")" "$$new" "$$release_commit"; \
	else \
		git tag -a -m "$$(printf '版本 %s\n' "$$new")" "$$new" "$$release_commit"; \
	fi; \
	git push "$(RELEASE_REMOTE)" "$$release_commit:refs/heads/main"; \
	printf "\n已推送 main，并在本地打好附注标签 %s。\n" "$$new"; \
	printf "标签**尚未**发布到远端：Go module proxy 一旦抓取标签就永久不可变，\n"; \
	printf "删除或覆盖都无法收回，因此等远端 CI 跑完再执行：\n\n    make push-tag\n\n"; \
	printf "push-tag 会自己核对这个 commit 的 CI 结论，未全绿会拒绝推送。\n\n"

push-tag: ## 发布第二步：远端 CI 通过后，把候选标签推送到远端
	@set -e; \
	$(release_check_local) \
	tag=$$(sed -nE 's/^const Version = "(v[0-9]+\.[0-9]+\.[0-9]+)"$$/\1/p' version.go); \
	tag_ref="refs/tags/$$tag"; \
	tag_object=$$(git rev-parse --verify "$$tag_ref" 2>/dev/null || true); \
	if [ -z "$$tag_object" ] || [ "$$(git rev-parse --verify "$$tag_object^{commit}")" != "$$candidate" ]; then \
		echo "✗ version.go、标签与本地候选提交必须一致"; exit 1; \
	fi; \
	$(release_check_remote) \
	checked_url=$$remote_url; \
	tag_refs=$$(GIT_TERMINAL_PROMPT=0 git ls-remote --tags "$$remote_url" "$$tag_ref" "$$tag_ref^{}"); \
	if [ -n "$$tag_refs" ]; then \
		published=$$(printf '%s\n' "$$tag_refs" | awk -v ref="$$tag_ref" '$$2 == ref { tag = $$1 } $$2 == ref "^{}" { commit = $$1 } END { print (commit != "" ? commit : tag) }'); \
		if [ "$$published" != "$$candidate" ]; then \
			printf '✗ 远端标签 %s 指向不同提交\n' "$$tag"; exit 1; \
		fi; \
		printf '✓ %s 已在远端，无需重复推送\n' "$$tag"; exit 0; \
	fi; \
	if [ "$$remote_main" != "$$candidate" ]; then \
		echo "✗ 标签提交与远端 main 不一致"; exit 1; \
	fi; \
	if [ "$(SKIP_CI_CHECK)" != "1" ]; then \
		repo=$$(printf '%s\n' "$$remote_url" | sed -nE -e 's#\.git$$##' -e 's#^(git@github\.com:|https://github\.com/|ssh://git@github\.com/)([A-Za-z0-9-]+/[A-Za-z0-9_.-]+)$$#\2#p'); \
		if [ -z "$$repo" ]; then \
			echo "✗ 无法从推送地址识别 GitHub 仓库"; exit 1; \
		fi; \
		printf '▶️ 核对 %s@%s 的 main push CI\n' "$$repo" "$$candidate"; \
		tok="$${GITHUB_TOKEN:-$$GH_TOKEN}"; \
		if [ -n "$$tok" ]; then auth="Authorization: Bearer $$tok"; else auth="X-No-Auth: 1"; fi; \
		api="https://api.github.com/repos/$$repo/actions/workflows/ci.yml/runs?branch=main&event=push&head_sha=$$candidate&per_page=1"; \
		if ! body=$$(printf '%s\n' "$$auth" | curl -fsS --connect-timeout 5 --max-time 30 \
			-H "Accept: application/vnd.github+json" -H "X-GitHub-Api-Version: 2022-11-28" -H @- "$$api"); then \
			echo "✗ 无法查询指定 CI 工作流"; exit 1; \
		fi; \
		printf '%s' "$$body" | python3 scripts/check-release-ci.py "$$candidate"; \
		echo "✓ CI 全绿"; \
	fi; \
	$(release_check_remote) \
	if [ "$$remote_url" != "$$checked_url" ] || [ "$$remote_main" != "$$candidate" ]; then \
		echo "✗ 检查期间推送地址或远端 main 已变化"; exit 1; \
	fi; \
	echo "▶️ 推送 $$tag 到 $(RELEASE_REMOTE)"; \
	git push "$(RELEASE_REMOTE)" "$$tag_object:$$tag_ref"; \
	printf "Published: %s\n" "$$tag"

release-patch: ## 发布 PATCH 版本（bug 修复 / 文档 / 内部重构）
	@$(MAKE) tag BUMP=patch

release-minor: ## 发布 MINOR 版本（向后兼容的新功能）
	@$(MAKE) tag BUMP=minor

gittag:
	git tag --sort=-version:refname | head -1

## 删除最近一次提交，但保留修改内容
delcommit:
	git reset --soft HEAD~1
