<script setup lang="ts">
import { computed, ref } from 'vue';
import { formatBytes } from '../../utils/format';
import type { ExtractFinding, ExtractScanCoverage } from './types';

// 每页档位：几千条命中时 50/页要翻几十页，给几档让用户自己权衡（一页的渲染量有界）
const PAGE_SIZES = [25, 50, 100, 200];

// pageOffset / pageSize 给了缺省值：这两个值是「分页大小属于页面」时代的产物，页面已经显式
// 传入；给默认值让只关心展示的调用方（测试、将来的纯展示用法）不必知道分页细节。
const props = withDefaults(defineProps<{
  resultApp: string;
  findingQuery: string;
  findingCategories: { key: string; label: string; count: number }[];
  categoryFilter: string;
  visibleFindings: ExtractFinding[];
  pagedFindings: ExtractFinding[];
  findingPage: number;
  findingPageCount: number;
  // 本页第一行在整份结果里的序号偏移：分页大小属于页面，面板不该自己再写一遍
  pageOffset?: number;
  // 每页条数：分页大小属于页面（ExtractView 决定），面板只负责展示与上报
  pageSize?: number;
  resultOutputDir: string;
  // 扫描覆盖摘要：缺省表示调用方没有这份数据（例如旧的测试夹具），不渲染。
  coverage?: ExtractScanCoverage;
  // 导出进行中：按钮禁用，避免重复弹保存对话框。
  exporting?: boolean;
}>(), { pageSize: 50, pageOffset: 0 });

// 只列前三条：问题清单是提示，不是日志；总数由 issues_omitted 说明。
const coverageIssues = computed(() => (props.coverage?.issues ?? []).slice(0, 3));
// 读取/遍历失败是结果可信度问题，和「条数多少」不是一类信息，单独着色。
const coverageHasErrors = computed(() => (props.coverage?.read_errors ?? 0) + (props.coverage?.walk_errors ?? 0) > 0);
// 分析上限来自后端，界面不写死「2 MB」——两者漂移时提示会变成假话。
const fileLimitLabel = computed(() => formatBytes(props.coverage?.file_limit ?? 0));

const emit = defineEmits<{
  'update:findingQuery': [value: string];
  'update:categoryFilter': [value: string];
  copyResults: [];
  copyFinding: [finding: ExtractFinding];
  viewSource: [finding: ExtractFinding];
  setPage: [page: number];
  setPageSize: [size: number];
  // 导出的是本次扫描的全部结果（不是当前筛选后的表格行），格式与脱敏由用户选。
  exportFindings: [format: 'json' | 'sarif', redact: boolean];
}>();

const exportFormat = ref<'json' | 'sarif'>('json');
const exportRedact = ref(false);

function requestExport() {
  if (!props.resultApp || props.exporting) return;
  emit('exportFindings', exportFormat.value, exportRedact.value);
}
</script>

<template>
  <div class="panel findings-panel" aria-live="polite">
    <header class="panel-header">
      <h2>敏感信息提取结果<span v-if="resultApp"> · {{ resultApp }}</span></h2>
      <div class="toolbar">
        <input v-if="resultApp" :value="findingQuery" class="search-input" type="search" aria-label="搜索敏感信息" placeholder="查找…" data-testid="finding-search" @input="emit('update:findingQuery', ($event.target as HTMLInputElement).value)">
        <template v-if="resultApp">
          <select v-model="exportFormat" class="export-format" data-testid="findings-export-format" aria-label="导出格式">
            <option value="json">JSON</option>
            <option value="sarif">SARIF</option>
          </select>
          <label class="check-inline export-redact"><input v-model="exportRedact" type="checkbox" data-testid="findings-export-redact"> 脱敏</label>
          <button class="secondary small" type="button" :disabled="!!exporting" data-testid="findings-export" title="导出本次扫描的全部结果（不受当前筛选影响）" @click="requestExport">{{ exporting ? '导出中…' : '导出' }}</button>
        </template>
        <button data-testid="copy-extract-results" class="secondary small" type="button" @click="emit('copyResults')">复制</button>
      </div>
    </header>

    <template v-if="resultApp">
      <div class="panel-section stack">
        <div class="category-tabs" data-testid="category-tabs">
          <button v-for="item in findingCategories" :key="item.key" class="chip" :class="{ active: categoryFilter === item.key }" :data-testid="`category-${item.key}`" type="button" @click="emit('update:categoryFilter', item.key)">{{ item.label }} <span class="chip-count">{{ item.count }}</span></button>
        </div>
      </div>

      <!-- 覆盖摘要跟着结果一起展示：0 条命中时，用户得先知道「扫了多少」，
           才能判断是没命中还是没扫到。 -->
      <p v-if="coverage" class="scan-coverage" :class="{ warn: coverageHasErrors }" data-testid="scan-coverage">
        已分析 {{ coverage.analyzed_files }} / {{ coverage.candidate_files }} 个候选文件（{{ formatBytes(coverage.analyzed_bytes) }} / {{ formatBytes(coverage.total_bytes) }}）<template v-if="coverage.ignored_files">；跳过 {{ coverage.ignored_files }} 个非源码文件</template><template v-if="coverage.truncated_files">；{{ coverage.truncated_files }} 个超过 {{ fileLimitLabel }}，仅分析前 {{ fileLimitLabel }}</template><template v-if="coverage.read_errors">；{{ coverage.read_errors }} 个读取失败</template><template v-if="coverage.walk_errors">；{{ coverage.walk_errors }} 个目录访问失败</template>
      </p>
      <ul v-if="coverageIssues.length" class="scan-issues" data-testid="scan-issues">
        <li v-for="issue in coverageIssues" :key="`${issue.file}:${issue.error}`">{{ issue.file }}：{{ issue.error }}</li>
        <li v-if="coverage?.issues_omitted">另有 {{ coverage.issues_omitted }} 条未显示</li>
      </ul>

      <template v-if="visibleFindings.length">
        <div class="table-wrap">
          <table class="data-table findings-table" data-testid="findings-table">
            <thead><tr><th class="index-col">序号</th><th>匹配结果</th><th>文件路径</th><th>查看源码</th></tr></thead>
            <tbody>
              <tr v-for="(finding, index) in pagedFindings" :key="finding.id" :data-testid="`finding-${finding.id}`">
                <td class="mono">{{ pageOffset + index + 1 }}</td>
                <td><code class="finding-value">{{ finding.value }}</code></td>
                <td class="mono">{{ finding.file }}:{{ finding.line }}</td>
                <td><div class="row-actions"><button class="secondary small" type="button" @click="emit('copyFinding', finding)">复制</button><button class="ghost small" type="button" :disabled="!resultOutputDir" @click="emit('viewSource', finding)">查看源码</button></div></td>
              </tr>
            </tbody>
          </table>
        </div>
        <!-- 分页留在表格的滚动区之外：表格滚到下面时，翻页控件不该跟着滚走 -->
        <!-- 只要有命中就显示这一条：条数、每页大小与翻页放在一起，单页时也看得到总数与页大小 -->
        <nav v-if="visibleFindings.length" class="finding-pagination" aria-label="扫描结果分页">
          <span>共 {{ visibleFindings.length }} 条<template v-if="findingPageCount > 1">，第 {{ findingPage }} / {{ findingPageCount }} 页</template></span>
          <label class="check-inline">每页
            <select :value="pageSize" data-testid="findings-page-size" aria-label="每页条数" @change="emit('setPageSize', Number(($event.target as HTMLSelectElement).value))">
              <option v-for="size in PAGE_SIZES" :key="size" :value="size">{{ size }}</option>
            </select>
          </label>
          <template v-if="findingPageCount > 1">
            <button class="ghost small" type="button" :disabled="findingPage === 1" @click="emit('setPage', findingPage - 1)">上一页</button>
            <button class="ghost small" type="button" :disabled="findingPage === findingPageCount" @click="emit('setPage', findingPage + 1)">下一页</button>
          </template>
        </nav>
      </template>
      <p v-else class="status-line panel-section" role="status">当前筛选下没有结构化发现。</p>

    </template>

    <div v-else class="empty-state findings-empty"><strong>等待选择小程序</strong><span>选择一个小程序并提取敏感信息后，结果将在这里显示。</span></div>
  </div>
</template>

<style scoped>
/* 结果表是这一页的主体：面板吃满分给它的高度，滚动发生在表格自己身上，
   而不是让整页滚走——那样滚到下面时列名就没了，看不出哪列是哪列。 */
.findings-panel { display: flex; flex-direction: column; min-height: 0; overflow: hidden; }

/* 表头/筛选/分页是固定框，只有表格滚动 */
.findings-panel > .panel-header,
.findings-panel > .panel-section,
.findings-panel > .finding-pagination { flex: none; }

/* 覆盖摘要与问题清单同属固定框：它们回答「这份结果覆盖了什么」，
   不随表格滚动。 */
.scan-coverage { color: var(--muted); flex: none; font-size: .76rem; margin: 0; padding: 0 .7rem .45rem; }
.scan-coverage.warn { color: var(--warning); }
.scan-issues { color: var(--muted); flex: none; font-size: .72rem; list-style: none; margin: 0; padding: 0 .7rem .5rem; }
.scan-issues li { overflow-wrap: anywhere; }

/* 表头这排只是标题、查找和复制，高度按内容压到最小，省下的都给结果表。标题里的
   appid 长短不一，换行会把这一排顶成两行（按钮跟着掉下去），所以标题自己截断、
   这一排不换行。分类页签自带内边距，section 的 1.1rem 会在页签和表头之间留空带。 */
.findings-panel > .panel-header { flex-wrap: nowrap; gap: .5rem; padding: .45rem .7rem; }
.findings-panel > .panel-header h2 { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.findings-panel > .panel-header .toolbar { flex: none; }
.findings-panel > .panel-section { padding: 0; }

.findings-panel .table-wrap { flex: 1 1 auto; }

/* border-collapse 的表格里，粘住的单元格带不走边框，用 inset 阴影把表头下沿补回来；
   表头必须自带底色，否则行会从它下面透出来。 */
.findings-table thead th {
  background: var(--panel-2);
  box-shadow: inset 0 -1px 0 var(--border);
  position: sticky;
  top: 0;
  z-index: 1;
}

.search-input { max-width: 16rem; min-width: 11rem; }
/* 全局 select 是 width:100%：表头这排只要内容宽，别把搜索框挤走。 */
.findings-panel > .panel-header select { width: auto; }
.export-redact { font-size: .76rem; white-space: nowrap; }
.findings-table td:first-child, .findings-table td:last-child { white-space: nowrap; }
.row-actions { display: flex; flex-wrap: nowrap; gap: .35rem; }
.finding-pagination { align-items: center; border-top: 1px solid var(--border); color: var(--muted); display: flex; font-size: .78rem; gap: .45rem; justify-content: flex-end; padding: .55rem .7rem; }
.finding-pagination span { margin-right: auto; }
/* 全局 select 是 width:100%：在分页条里会吃掉整行，收成内容宽 */
.finding-pagination select { width: auto; }
.category-tabs { align-items: stretch; border-bottom: 1px solid var(--border); display: flex; gap: .35rem; overflow-x: auto; padding: 0 .5rem; }
.category-tabs .chip { align-items: center; background: transparent; border: 0; border-bottom: 2px solid transparent; border-radius: 0; color: var(--muted); display: inline-flex; flex: none; gap: .35rem; padding: .5rem .6rem .4rem; white-space: nowrap; }
.category-tabs .chip:hover { background: var(--panel-2); color: var(--text); }
.category-tabs .chip.active { background: transparent; border-bottom-color: var(--accent); color: var(--accent); }
.chip-count { color: var(--muted); font-family: var(--mono); font-size: .72rem; }
.findings-table .index-col { width: 2.6rem; }
.finding-value { display: block; font-family: var(--mono); font-size: .78rem; margin-top: .15rem; overflow-wrap: anywhere; }
.findings-empty { margin: 3rem 1rem; }
</style>
