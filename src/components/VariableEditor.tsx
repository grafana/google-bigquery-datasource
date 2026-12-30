import React, { ComponentProps } from 'react';

import { CustomVariableSupport } from '@grafana/data';

import { BigQueryDatasource } from '../datasource';
import { BigQueryQueryNG } from '../types';

import { QueryEditor } from './QueryEditor';

type Props = ComponentProps<CustomVariableSupport<BigQueryDatasource, BigQueryQueryNG>['editor']>;

export function VariableEditor(props: Props) {
  const { onChange } = props;
  // Grafana (QueryVariableEditor.getQueryDef) builds the variable `definition` from `query.query` when it is a string;
  // without it the saved definition is empty.
  const onQueryChange = (query: BigQueryQueryNG) => onChange({ ...query, query: query.rawSql ?? '' });

  return (
    <QueryEditor
      {...props}
      onChange={onQueryChange}
      query={{ ...props.query, refId: 'tempvar' }}
      showRunButton={false}
    />
  );
}
