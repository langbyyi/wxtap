import { mount } from '@vue/test-utils';
import { describe, expect, it } from 'vitest';
import ExtractFindingsPanel from './ExtractFindingsPanel.vue';

const finding = { id: 'f1', category: 'secret', title: 'Token', severity: 'high' as const, value: 'raw', masked: '***', file: 'app.js', line: 3 };

describe('ExtractFindingsPanel', () => {
  it('emits filters and finding actions while rendering the result table', async () => {
    const wrapper = mount(ExtractFindingsPanel, {
      props: {
        resultApp: 'wx1', findingQuery: '', findingCategories: [{ key: 'secret', label: '账号密码', count: 1 }],
        categoryFilter: 'all', visibleFindings: [finding], pagedFindings: [finding], findingPage: 2, findingPageCount: 2, pageOffset: 50, resultOutputDir: 'C:/out',
      },
    });

    // 序号接着上一页往下排：分页大小由页面给，面板不自己算
    expect(wrapper.get('[data-testid="finding-f1"] td').text()).toBe('51');

    await wrapper.get('[data-testid="finding-search"]').setValue('token');
    await wrapper.get('[data-testid="finding-f1"] button').trigger('click');
    await wrapper.get('[data-testid="category-secret"]').trigger('click');

    expect(wrapper.emitted('update:findingQuery')).toEqual([['token']]);
    expect(wrapper.emitted('copyFinding')).toEqual([[finding]]);
    expect(wrapper.emitted('update:categoryFilter')).toEqual([['secret']]);
    expect(wrapper.find('[data-testid="severity-high"]').exists()).toBe(false);
  });

  // 表格是唯一滚动的东西，表头粘在它的顶端；翻页控件必须在滚动区之外，否则表格
  // 滚到下面时翻页也跟着滚走（jsdom 没有布局，能守的就是这个结构）。
  it('keeps the pagination outside the scrolling table area', () => {    const wrapper = mount(ExtractFindingsPanel, {
      props: {
        resultApp: 'wx1', findingQuery: '', findingCategories: [{ key: 'secret', label: '账号密码', count: 120 }],
        categoryFilter: 'all', visibleFindings: [finding], pagedFindings: [finding], findingPage: 1, findingPageCount: 3, pageOffset: 0, resultOutputDir: 'C:/out',
      },
    });

    const wrap = wrapper.get('.table-wrap');
    expect(wrap.find('table').exists()).toBe(true);
    expect(wrap.find('.finding-pagination').exists()).toBe(false);
    expect(wrapper.get('.findings-panel .finding-pagination').text()).toContain('第 1 / 3 页');
  });

  // 0 条命中时，覆盖摘要必须说明扫了多少、哪些没扫到；否则干净结果与残缺扫描
  // 在界面上长得一样。
  it('reports scan coverage and unreadable files next to the results', () => {
    const wrapper = mount(ExtractFindingsPanel, {
      props: {
        resultApp: 'wx1', findingQuery: '', findingCategories: [], categoryFilter: 'all',
        visibleFindings: [], pagedFindings: [], findingPage: 1, findingPageCount: 1, resultOutputDir: 'C:/out',
        coverage: {
          candidate_files: 4, analyzed_files: 3, ignored_files: 1, truncated_files: 1,
          read_errors: 1, walk_errors: 0, file_limit: 2_000_000,
          analyzed_bytes: 2_500_000, total_bytes: 4_000_000,
          issues: [{ file: 'huge.js', error: 'permission denied' }],
        },
      },
    });

    const text = wrapper.get('[data-testid="scan-coverage"]').text();
    expect(text).toContain('已分析 3 / 4 个候选文件');
    expect(text).toContain('2.5 MB / 4.0 MB');
    expect(text).toContain('1 个超过 2.0 MB，仅分析前 2.0 MB');
    expect(text).toContain('1 个读取失败');
    expect(wrapper.get('[data-testid="scan-issues"]').text()).toContain('huge.js：permission denied');
    expect(wrapper.get('[data-testid="scan-coverage"]').classes()).toContain('warn');
  });

  // 导出的是整份扫描结果：格式与是否脱敏都必须由调用方明确收到，不能猜默认值。
  it('offers JSON/SARIF export with an explicit redact switch', async () => {
    const wrapper = mount(ExtractFindingsPanel, {
      props: {
        resultApp: 'wx1', findingQuery: '', findingCategories: [{ key: 'secret', label: '账号密码', count: 1 }],
        categoryFilter: 'all', visibleFindings: [finding], pagedFindings: [finding], findingPage: 1, findingPageCount: 1,
        resultOutputDir: 'C:/out',
      },
    });

    await wrapper.get('[data-testid="findings-export-format"]').setValue('sarif');
    await wrapper.get('[data-testid="findings-export-redact"]').setValue(true);
    await wrapper.get('[data-testid="findings-export"]').trigger('click');
    expect(wrapper.emitted('exportFindings')).toEqual([['sarif', true]]);

    await wrapper.setProps({ exporting: true });
    expect(wrapper.get('[data-testid="findings-export"]').attributes('disabled')).toBeDefined();
  });
});
