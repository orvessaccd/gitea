# 仓库活动页的加载与缓存

仓库的「活动」总览位于 `/{owner}/{repo}/activity`。当前页先返回导航、时间范围和各区块的占位内容。Vue 分别加载协作统计、发布和议题明细、Git 统计及作者排行。切换周期同步地址栏并取消上次请求，可通过前进、后退和刷新恢复周期。某一项出错可单独重试。

## 当前行为

- [x] Go 首屏保留权限检查、页面标题、周期和默认分支校验，把统计移到独立的 JSON 请求。
- [x] 按区块请求可见数据。代码统计和作者排行共享扫描结果，浏览器不会收到原始邮箱集合。
- [x] 数据库聚合计数，明细分页并批量加载关联。默认每页 20 项，最多 50 项。
- [x] 协作统计缓存 60 秒，Git 统计缓存 5 分钟。缓存键包含仓库、周期、归一时间窗、区块和数据版本。响应按请求鉴权，不允许外部共享缓存复用用户响应。
- [x] 分支变动、发布、PR、议题和评论事件使对应缓存失效。撤销访问后即使旧统计仍在缓存中，后续请求也必须重新通过权限检查。
- [x] 同一份统计生成期间合并重复任务，每个仓库同时最多一份 Git 统计，默认全站最多 4 份。持锁的首个代码数据请求可等待 2 秒，协作查询可等待 50 毫秒。未完成时返回 HTTP 202 和建议重试时间，前端有界退避。等待只发生在独立数据接口。
- [x] 桌面和手机均保留周期选择、历史导航、加载、更新时间、局部错误和重试。多实例部署需使用共享缓存与共享全局锁。

相关实现见[页面处理器](../routers/web/repo/activity.go)、[统计服务](../services/repository/activity.go)、[Vue 总览](../web_src/js/components/RepoActivity.vue)和[集成测试](../tests/integration/repo_activity_test.go)。

## 原始问题与对照基线

核查基线为 [main 的 52cd0b2](https://github.com/orvessaccd/gitea/tree/52cd0b24ed44ec9b4b3acaf02ed872d06c713432)。本文所说的「动态」指仓库的「活动」总览（Pulse），地址为 `/{owner}/{repo}/activity`，与用户首页的动态流分开。

**原实现**　总览会等 Go 完成当前用户可读的统计后才开始返回 HTML。Vue 作者图使用 HTML 中预先写入的数据。沿这条调用链没有发现能在不同请求间复用的总览统计结果缓存。大仓库或长时间窗口会让统计耗时直接进入首字节等待时间（TTFB）。本次为源码核查，尚未采集线上耗时，不能确定哪一项占比最高。

### 改造前的四个页面

| 页面 | 首次响应与数据来源 | 缓存行为 |
| --- | --- | --- |
| 活动总览 `/activity`、`/activity/{period}` | Go 同步查询并渲染列表，Vue 从页面数据绘制作者图 | 未见跨请求的汇总缓存，切换周期会重新请求页面 |
| 贡献者 `/activity/contributors` | Vue 挂载后请求 `/data` | 与下面两页共享贡献统计，缓存 600 秒 |
| 代码频率 `/activity/code-frequency` | Vue 异步获取周统计 | 使用同一贡献统计缓存 |
| 最近提交 `/activity/recent-commits` | Vue 异步请求，后端复用代码频率处理器 | 使用同一贡献统计缓存 |

三个图表子页的[路由](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/routers/web/web.go#L1610-L1632)与总览分开。[贡献统计服务](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/services/repository/contributors_graph.go#L27-L35)按仓库全名和版本标识缓存结果，当前页面传入默认分支名。首次未命中时[后台生成并合并进程内的重复请求](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/services/repository/contributors_graph.go#L79-L108)。发起生成的数据请求最多等 5 秒，若仍未就绪则[返回 202](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/routers/web/repo/code_frequency.go#L30-L41)，[前端稍后重试](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/web_src/js/components/RepoCodeFrequency.vue#L48-L64)。这份统计不能直接代表总览选定时间窗内的所有分支。

### 改造前的首屏等待

1. [页面处理器](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/routers/web/repo/activity.go#L22-L82)先选时间窗，默认最近一周。若可读代码，则核对默认分支，再按发布、议题、PR 和代码权限请求统计。
2. [统计入口](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/models/activities/repo_activity.go#L48-L83)顺序执行发布、PR、Issue、未解决讨论和 Git 统计。四项权限都开放时，[各统计函数](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/models/activities/repo_activity.go#L191-L375)中可数到 12 处直接列表或聚合查询调用，分别为 2、4、5、1 次，另有 PR 属性加载、分支和用户查询。这个数字并非实测 SQL 总条数。部分明细在服务端一次取全并[遍历输出](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/templates/repo/pulse.tmpl#L120-L224)。
3. [Git 统计](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/modules/git/repo_stats.go#L41-L78)用一次 [git log --branches=* --since](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/modules/git/repo_stats.go#L92-L107) 遍历时间窗内各分支提交，在内存中建立提交映射并汇总作者。随后沿默认分支首父链确定范围。有变更时再运行[带重命名识别的 git diff --shortstat](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/modules/git/repo_compare.go#L51-L57)获取净增删行和文件数。
4. [作者排名](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/models/activities/repo_activity.go#L94-L128)批量匹配邮箱、合并同一账号并排序，取前 10 名写入 `PageData`。此后才调用 [ctx.HTML](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/routers/web/repo/activity.go#L74-L82) 开始[写响应头和执行模板](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/modules/templates/page.go#L47-L59)。
5. 浏览器挂载 [RepoActivityTopAuthors.vue](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/web_src/js/components/RepoActivityTopAuthors.vue#L18-L24)，直接读取 `window.config.pageData.repoActivityTopAuthors`。仓库虽有 [activity_author_data 接口](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/routers/web/repo/activity.go#L85-L116)，当前总览未通过它异步获取排名。直接再调一次会重复遍历 Git 历史。

[周期选择器](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/templates/repo/pulse.tmpl#L11-L17)使用普通链接。网页中间件[设置默认缓存策略](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/services/context/context.go#L174)，通常为 [`max-age=0, private, must-revalidate`](https://github.com/orvessaccd/gitea/blob/52cd0b24ed44ec9b4b3acaf02ed872d06c713432/modules/httpcache/httpcache.go#L23-L40)。浏览器复用前需要重新验证。该策略与数据库缓冲、操作系统文件缓存、外部反向代理及应用层聚合结果缓存是不同机制。

## 性能观测建议

在同一仓库、时间窗和权限下，分别记录 HTML 首字节、首次可见统计和全部区块就绪时间。区分首次访问和复访，并核对复访时是否再次执行 Git 历史及差异统计。需要定位耗时时再分别查看 SQL、Git 历史遍历、差异统计、作者归并和浏览器绘图。开发机的绝对耗时不能直接用作生产服务指标。

企业权限、存储和流量计量见[企业与配额运维指南](enterprise-operations.zh-CN.md)。
