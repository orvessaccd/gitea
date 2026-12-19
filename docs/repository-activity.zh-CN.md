# 仓库动态页的加载与缓存

核查基线为 [main 的 52cd0b2](https://github.com/orvessaccd/gitea/tree/52cd0b24ed44ec9b4b3acaf02ed872d06c713432)。本文所说的「动态」指仓库的「活动」总览（Pulse），地址为 `/{owner}/{repo}/activity`，与用户首页的动态流分开。

**结论**　总览会等 Go 完成当前用户可读的统计后才开始返回 HTML。Vue 作者图使用 HTML 中预先写入的数据。沿这条调用链没有发现能在不同请求间复用的总览统计结果缓存。大仓库或长时间窗口会让统计耗时直接进入首字节等待时间（TTFB）。本次为源码核查，尚未采集线上耗时，不能确定哪一项占比最高。

## 四个页面的区别

| 页面 | 首次响应与数据来源 | 缓存行为 |
| --- | --- | --- |
| 活动总览 `/activity`、`/activity/{period}` | Go 同步查询并渲染列表，Vue 从页面数据绘制作者图 | 未见跨请求的汇总缓存，切换周期会重新请求页面 |
| 贡献者 `/activity/contributors` | Vue 挂载后请求 `/data` | 与下面两页共享贡献统计，缓存 600 秒 |
| 代码频率 `/activity/code-frequency` | Vue 异步获取周统计 | 使用同一贡献统计缓存 |
| 最近提交 `/activity/recent-commits` | Vue 异步请求，后端复用代码频率处理器 | 使用同一贡献统计缓存 |

三个图表子页的[路由](../routers/web/web.go#L1610-L1632)与总览分开。[贡献统计服务](../services/repository/contributors_graph.go#L27-L35)按仓库全名和版本标识缓存结果，当前页面传入默认分支名。首次未命中时[后台生成并合并进程内的重复请求](../services/repository/contributors_graph.go#L79-L108)。发起生成的数据请求最多等 5 秒，若仍未就绪则[返回 202](../routers/web/repo/code_frequency.go#L30-L41)，[前端稍后重试](../web_src/js/components/RepoCodeFrequency.vue#L48-L64)。这份统计不能直接代表总览选定时间窗内的所有分支。

## 总览为什么会等

1. [页面处理器](../routers/web/repo/activity.go#L22-L82)先选时间窗，默认最近一周。若可读代码，则核对默认分支，再按发布、议题、PR 和代码权限请求统计。
2. [统计入口](../models/activities/repo_activity.go#L48-L83)顺序执行发布、PR、Issue、未解决讨论和 Git 统计。四项权限都开放时，[各统计函数](../models/activities/repo_activity.go#L191-L375)中可数到 12 处直接列表或聚合查询调用，分别为 2、4、5、1 次，另有 PR 属性加载、分支和用户查询。这个数字并非实测 SQL 总条数。部分明细在服务端一次取全并[遍历输出](../templates/repo/pulse.tmpl#L120-L224)。
3. [Git 统计](../modules/git/repo_stats.go#L41-L78)用一次 [git log --branches=* --since](../modules/git/repo_stats.go#L92-L107) 遍历时间窗内各分支提交，在内存中建立提交映射并汇总作者。随后沿默认分支首父链确定范围；有变更时再运行[带重命名识别的 git diff --shortstat](../modules/git/repo_compare.go#L51-L57)获取净增删行和文件数。
4. [作者排名](../models/activities/repo_activity.go#L94-L128)批量匹配邮箱、合并同一账号并排序，取前 10 名写入 `PageData`。此后才调用 [ctx.HTML](../routers/web/repo/activity.go#L74-L82) 开始[写响应头和执行模板](../modules/templates/page.go#L47-L59)。
5. 浏览器挂载 [RepoActivityTopAuthors.vue](../web_src/js/components/RepoActivityTopAuthors.vue#L18-L24)，直接读取 `window.config.pageData.repoActivityTopAuthors`。仓库虽有 [activity_author_data 接口](../routers/web/repo/activity.go#L85-L116)，当前总览未通过它异步获取排名。直接再调一次会重复遍历 Git 历史。

[周期选择器](../templates/repo/pulse.tmpl#L11-L17)使用普通链接。网页中间件[设置默认缓存策略](../services/context/context.go#L174)，通常为 [`max-age=0, private, must-revalidate`](../modules/httpcache/httpcache.go#L23-L40)。浏览器复用前需要重新验证。该策略与数据库缓冲、操作系统文件缓存、外部反向代理及应用层聚合结果缓存是不同机制。

## 优化清单

- [ ] **缩短首次响应。** Go 保留鉴权、仓库与默认分支校验、页面标题、周期选择和占位区。首个 HTML 请求不执行汇总查询、Git 历史扫描或差异统计。保留无权限、空仓库和默认分支不存在时的原有语义。
- [ ] **按区块异步加载。** Vue 分别加载协作汇总、发布和议题明细、代码统计。Go 继续做聚合，浏览器只取可展示的结果。代码统计与作者榜共用一次扫描，返回必要的作者展示字段，不向浏览器发送原始提交映射或邮箱集合。
- [ ] **减少查询量。** 汇总使用数据库聚合，明细按需分页，批量加载必要关联。保留原有计数、合并提交处理、作者归并、默认分支净变更等统计口径。权限不同的模块可独立返回。
- [ ] **缓存统计数据。** 建议初始有效期为协作汇总 60 秒、Git 统计 5 分钟，按实测调整。按仓库 ID、周期、归一化时间窗、数据版本及有效权限区分。避免精确到每次请求的当前时间导致缓存始终不命中。每次返回前仍须重新鉴权。
- [ ] **精准失效。** 任意分支推送、强推、删除、默认分支变化均影响全分支统计。发布、议题、评论和 PR 变更只刷新相关数据。组织转移、企业成员撤权、可见性或功能单元权限变化时禁止复用越权结果。时间窗自然滑动依靠过期刷新。
- [ ] **控制并发和失败。** 同一份统计同时只生成一次，限制每仓库及全站后台 Git 任务数。多实例用共享缓存和有期限的任务锁。冷缓存时返回 202 和建议重试时间，客户端有界退避，切换周期取消旧请求，失败仅重试相关区块。
- [ ] **保留交互。** 切换周期同步 URL，支持刷新、前进、后退和复制链接。显示更新时刻、加载、空数据和局部错误状态。桌面 1920 × 1080 和手机 390 × 844 触控视口分别检查。

## 验收与定位

| 检查项 | 验收方式 |
| --- | --- |
| 首屏 | 同仓库、同周期和同权限记录改造前后的 HTML TTFB、首个可见统计与全部区块就绪时间，分别报告冷、热缓存 p50 和 p95 |
| 耗时归因 | 分别记录各组 SQL 耗时、结果行数、Git 日志遍历、差异统计、作者归并、模板执行及响应大小。阻塞 Git 统计时，首屏和可独立加载的议题列表仍可用 |
| 缓存效果 | 同一时间窗连续访问，热缓存不再启动同一统计的 Git 命令。并发冷请求只生成一份结果，更新其他分支后全分支统计可刷新 |
| 权限与正确性 | 对比新旧结果，覆盖仅能读 Issue、无法读代码、企业内部组织、外部协作者、成员撤权、空仓库和默认分支缺失。缓存命中不能扩大可见范围 |
| 前端回归 | 在[现有集成测试](../tests/integration/repo_activity_test.go)基础上拆分初始 HTML 与数据接口断言。快速切换周、月、年时不展示过期请求结果，单个区块失败不会清空其他统计 |

企业权限及计量口径见[企业、用量与配额管理功能清单](enterprise-and-quotas.zh-CN.md)。
