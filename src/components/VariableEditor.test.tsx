import React from 'react';

import { render } from '@testing-library/react';

import { QueryEditor } from './QueryEditor';
import { VariableEditor } from './VariableEditor';

jest.mock('./QueryEditor', () => ({
  QueryEditor: jest.fn(() => null),
}));

describe('VariableEditor', () => {
  it('sets query (read by Grafana for the variable definition) from rawSql when the query changes', () => {
    const onChange = jest.fn();
    render(<VariableEditor {...({ query: { refId: 'A', rawSql: '' }, onChange, datasource: {} } as any)} />);

    const { onChange: innerOnChange } = (QueryEditor as jest.Mock).mock.calls[0][0];
    innerOnChange({ refId: 'tempvar', rawSql: 'SELECT schema_name FROM x', rawQuery: true });

    expect(onChange).toHaveBeenCalledWith(
      expect.objectContaining({ rawSql: 'SELECT schema_name FROM x', query: 'SELECT schema_name FROM x' })
    );
  });
});
